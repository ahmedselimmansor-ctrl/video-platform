package app.videoplatform.upload

import android.content.ContentResolver
import android.net.Uri
import android.provider.OpenableColumns
import app.videoplatform.data.api.CreateUploadRequest
import app.videoplatform.data.api.VideoPlatformApi
import app.videoplatform.data.api.UploadSessionDto
import dagger.hilt.android.qualifiers.ApplicationContext
import java.io.IOException
import java.util.UUID
import javax.inject.Inject
import javax.inject.Singleton
import kotlin.math.min
import kotlin.random.Random
import kotlinx.coroutines.delay
import okhttp3.MediaType.Companion.toMediaTypeOrNull
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody

/**
 * Uploads a file directly to Cloud Storage in resumable chunks.
 *
 * The bytes never pass through our API: upload-service mints a signed session
 * URI and this class PUTs to it. That keeps upload throughput off our compute
 * and makes an interrupted 4 GB upload resume from the last committed byte
 * instead of restarting.
 */
@Singleton
class ResumableUploader @Inject constructor(
    @ApplicationContext private val context: android.content.Context,
    private val api: VideoPlatformApi,
    private val http: OkHttpClient,
) {

    /**
     * Uploads [fileUri], reporting progress as a percentage.
     *
     * @return the video ID the upload was recorded against.
     */
    suspend fun upload(
        fileUri: Uri,
        title: String,
        onProgress: (Int) -> Unit,
    ): String {
        val resolver = context.contentResolver
        val (displayName, sizeBytes) = describe(resolver, fileUri)
        val contentType = resolver.getType(fileUri) ?: "video/mp4"

        // Generated once and reused across retries, so a flaky mobile
        // connection cannot turn one upload into several orphaned staging
        // objects.
        val idempotencyKey = UUID.randomUUID().toString()

        val session = api.createUpload(
            idempotencyKey,
            CreateUploadRequest(
                filename = displayName,
                contentType = contentType,
                sizeBytes = sizeBytes,
                title = title.ifBlank { displayName },
            ),
        )

        uploadChunks(resolver, fileUri, session, sizeBytes, contentType, onProgress)
        return session.videoId
    }

    private suspend fun uploadChunks(
        resolver: ContentResolver,
        fileUri: Uri,
        session: UploadSessionDto,
        totalBytes: Long,
        contentType: String,
        onProgress: (Int) -> Unit,
    ) {
        val chunkSize = session.chunkSize.toInt()

        // Ask storage what it already holds. Zero on a fresh upload; on a
        // resume it is exactly where to continue from.
        var offset = queryCommittedOffset(session.uploadUrl, totalBytes)

        while (offset < totalBytes) {
            val end = min(offset + chunkSize, totalBytes)
            val chunk = readRange(resolver, fileUri, offset, (end - offset).toInt())

            offset = putChunkWithRetry(
                sessionUri = session.uploadUrl,
                chunk = chunk,
                start = offset,
                end = end,
                totalBytes = totalBytes,
                contentType = contentType,
            )

            onProgress(((offset * 100) / totalBytes).toInt())
        }

        // A hint that shortens perceived latency. The authoritative trigger is
        // the storage finalize event, so a failure here does not stall the
        // pipeline.
        runCatching { api.uploadSession(session.sessionId) }
    }

    /**
     * Queries the resumable session: an empty PUT with a wildcard Content-Range.
     * Storage answers 308 with a Range header describing what it holds.
     */
    private fun queryCommittedOffset(sessionUri: String, totalBytes: Long): Long {
        val request = Request.Builder()
            .url(sessionUri)
            .put(ByteArray(0).toRequestBody(null))
            .header("Content-Range", "bytes */$totalBytes")
            .build()

        http.newCall(request).execute().use { response ->
            return when (response.code) {
                200, 201 -> totalBytes // already complete
                308 -> response.header("Range")
                    ?.substringAfter('-')
                    ?.toLongOrNull()
                    ?.plus(1)
                    ?: 0L
                404, 410 -> throw IOException("This upload session has expired. Start again.")
                else -> 0L
            }
        }
    }

    /**
     * Uploads one chunk with exponential backoff and full jitter.
     *
     * Jitter matters even for one client: several queued uploads would
     * otherwise retry in lockstep against the same momentarily-degraded
     * connection.
     */
    private suspend fun putChunkWithRetry(
        sessionUri: String,
        chunk: ByteArray,
        start: Long,
        end: Long,
        totalBytes: Long,
        contentType: String,
    ): Long {
        var lastError: IOException? = null

        repeat(MAX_CHUNK_RETRIES) { attempt ->
            if (attempt > 0) {
                val capped = min(30_000L, 500L * (1L shl attempt))
                delay((capped * (0.5 + Random.nextDouble() * 0.5)).toLong())

                // Re-query rather than assuming: the failed attempt may in fact
                // have committed, and re-sending would corrupt the object.
                val committed = queryCommittedOffset(sessionUri, totalBytes)
                if (committed >= end) return committed
            }

            val request = Request.Builder()
                .url(sessionUri)
                .put(chunk.toRequestBody(contentType.toMediaTypeOrNull()))
                .header("Content-Range", "bytes $start-${end - 1}/$totalBytes")
                .build()

            try {
                http.newCall(request).execute().use { response ->
                    when (response.code) {
                        200, 201 -> return totalBytes
                        308 -> return response.header("Range")
                            ?.substringAfter('-')
                            ?.toLongOrNull()
                            ?.plus(1)
                            ?: end
                        // A permanent rejection — a retry cannot change it.
                        400, 403, 404 ->
                            throw IOException("Upload rejected by storage (HTTP ${response.code}).")
                        else -> lastError = IOException("Chunk failed with HTTP ${response.code}")
                    }
                }
            } catch (e: IOException) {
                if (e.message?.startsWith("Upload rejected") == true) throw e
                lastError = e
            }
        }

        throw lastError ?: IOException("Chunk upload failed")
    }

    /**
     * Reads a byte range without mapping the whole file into memory — the
     * point of chunking is that a 4 GB video never has to fit in the heap.
     */
    private fun readRange(
        resolver: ContentResolver,
        uri: Uri,
        offset: Long,
        length: Int,
    ): ByteArray {
        resolver.openInputStream(uri)?.use { stream ->
            var skipped = 0L
            while (skipped < offset) {
                val n = stream.skip(offset - skipped)
                if (n <= 0) throw IOException("Could not seek to offset $offset")
                skipped += n
            }

            val buffer = ByteArray(length)
            var read = 0
            while (read < length) {
                val n = stream.read(buffer, read, length - read)
                if (n < 0) break
                read += n
            }
            return if (read == length) buffer else buffer.copyOf(read)
        }
        throw IOException("Could not open $uri")
    }

    private fun describe(resolver: ContentResolver, uri: Uri): Pair<String, Long> {
        resolver.query(uri, null, null, null, null)?.use { cursor ->
            if (cursor.moveToFirst()) {
                val nameIndex = cursor.getColumnIndex(OpenableColumns.DISPLAY_NAME)
                val sizeIndex = cursor.getColumnIndex(OpenableColumns.SIZE)

                val name = if (nameIndex >= 0) cursor.getString(nameIndex) else "video.mp4"
                val size = if (sizeIndex >= 0) cursor.getLong(sizeIndex) else -1L
                if (size > 0) return name to size
            }
        }
        throw IOException("Could not determine the size of the selected file")
    }

    private companion object {
        const val MAX_CHUNK_RETRIES = 5
    }
}
