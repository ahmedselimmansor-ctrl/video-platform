package app.videoplatform.data.api

import com.squareup.moshi.Json
import com.squareup.moshi.JsonClass
import retrofit2.http.Body
import retrofit2.http.DELETE
import retrofit2.http.GET
import retrofit2.http.Header
import retrofit2.http.PUT
import retrofit2.http.POST
import retrofit2.http.Path
import retrofit2.http.Query

interface VideoPlatformApi {

    @GET("v1/feed/home")
    suspend fun homeFeed(
        @Query("limit") limit: Int = 20,
        @Query("cursor") cursor: String? = null,
    ): FeedPageDto

    @GET("v1/feed/subscriptions")
    suspend fun subscriptionFeed(
        @Query("limit") limit: Int = 20,
        @Query("cursor") cursor: String? = null,
    ): FeedPageDto

    @GET("v1/videos/{videoId}")
    suspend fun video(@Path("videoId") videoId: String): VideoDetailDto

    @GET("v1/videos/{videoId}/playback")
    suspend fun playback(@Path("videoId") videoId: String): PlaybackDto

    /**
     * A reaction is a PUT because it sets state rather than incrementing it:
     * applying "this user likes this video" twice is the same as applying it
     * once, which is what makes it safe to retry without an idempotency key.
     */
    @PUT("v1/videos/{videoId}/reaction")
    suspend fun setReaction(
        @Path("videoId") videoId: String,
        @Body body: ReactionRequest,
    ): ReactionResponse

    @PUT("v1/videos/{videoId}/progress")
    suspend fun saveProgress(
        @Path("videoId") videoId: String,
        @Body body: ProgressRequest,
    )

    /** Playback telemetry. Batched by the client into ten-second windows. */
    @PUT("v1/videos/{videoId}/view")
    suspend fun recordView(
        @Path("videoId") videoId: String,
        @Body body: ViewBeaconRequest,
    )

    /**
     * Creates a resumable upload session.
     *
     * The Idempotency-Key is generated once per upload attempt and reused on
     * retry, so a flaky mobile connection cannot turn one upload into several
     * orphaned staging objects.
     */
    @POST("v1/uploads")
    suspend fun createUpload(
        @Header("Idempotency-Key") idempotencyKey: String,
        @Body body: CreateUploadRequest,
    ): UploadSessionDto

    @GET("v1/uploads/{sessionId}")
    suspend fun uploadSession(@Path("sessionId") sessionId: String): UploadSessionDto

    @DELETE("v1/uploads/{sessionId}")
    suspend fun abortUpload(@Path("sessionId") sessionId: String)
}

@JsonClass(generateAdapter = true)
data class FeedPageDto(
    val items: List<VideoSummaryDto> = emptyList(),
    @Json(name = "nextCursor") val nextCursor: String? = null,
    /** True when a candidate source was unavailable and the feed fell back. */
    val degraded: Boolean = false,
)

@JsonClass(generateAdapter = true)
data class VideoSummaryDto(
    val videoId: String,
    val ownerId: String,
    val title: String,
    val thumbnailUrl: String? = null,
    val durationMs: Long? = null,
    val publishedAt: String? = null,
    val viewCount: Long? = null,
)

@JsonClass(generateAdapter = true)
data class VideoDetailDto(
    val videoId: String,
    val ownerId: String,
    val title: String,
    val description: String? = null,
    val thumbnailUrl: String? = null,
    val durationMs: Long? = null,
    val publishedAt: String? = null,
    val status: String,
    val visibility: String,
    val renditions: List<String> = emptyList(),
    val stats: StatsDto? = null,
    /** Set when the counter service was unreachable and these are last-known. */
    val statsStale: Boolean = false,
)

@JsonClass(generateAdapter = true)
data class StatsDto(
    val viewCount: Long = 0,
    val likeCount: Long = 0,
    val dislikeCount: Long = 0,
)

@JsonClass(generateAdapter = true)
data class PlaybackDto(
    val hlsManifestUrl: String? = null,
    val dashManifestUrl: String? = null,
    val storyboardVttUrl: String? = null,
    val playable: Boolean = false,
    val denialReason: String? = null,
)

@JsonClass(generateAdapter = true)
data class ReactionRequest(val type: String)

@JsonClass(generateAdapter = true)
data class ReactionResponse(val reaction: String, val counters: StatsDto? = null)

@JsonClass(generateAdapter = true)
data class ProgressRequest(val positionMs: Long, val durationMs: Long)

@JsonClass(generateAdapter = true)
data class ViewBeaconRequest(
    val eventId: String,
    val sessionId: String,
    val watchMs: Long,
    val positionMs: Long,
    val rendition: String,
    val bufferingMs: Long,
    val startupMs: Long,
    val deviceType: String = "android",
)

@JsonClass(generateAdapter = true)
data class CreateUploadRequest(
    val filename: String,
    val contentType: String,
    val sizeBytes: Long,
    val title: String? = null,
    val visibility: String = "private",
)

@JsonClass(generateAdapter = true)
data class UploadSessionDto(
    @Json(name = "session_id") val sessionId: String,
    @Json(name = "video_id") val videoId: String,
    @Json(name = "upload_url") val uploadUrl: String,
    @Json(name = "chunk_size") val chunkSize: Long,
    @Json(name = "received_size") val receivedSize: Long = 0,
    val status: String = "pending",
)

/**
 * RFC 9457 problem document. Every service in the platform returns this shape,
 * so the app can switch on a stable `type` instead of matching on messages.
 */
@JsonClass(generateAdapter = true)
data class ProblemDto(
    val type: String,
    val title: String,
    val status: Int,
    val detail: String? = null,
    @Json(name = "retry_after") val retryAfter: Int? = null,
    val errors: Map<String, String>? = null,
) {
    /** Stable identifier, e.g. "quota-exceeded". */
    val reason: String get() = type.substringAfterLast('/')
}
