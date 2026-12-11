package app.videoplatform.data.auth

import app.videoplatform.BuildConfig
import com.squareup.moshi.JsonClass
import com.squareup.moshi.Moshi
import java.io.IOException
import javax.inject.Inject
import javax.inject.Singleton
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody

/**
 * Redeems a refresh token for a new pair.
 *
 * This deliberately uses its own OkHttp client, not the app's.
 *
 * The app's client carries an Authenticator that calls back into TokenStore on
 * a 401. Refreshing through it would recurse: refresh gets a 401, the
 * Authenticator fires, which refreshes again, which gets a 401. A separate
 * client with no Authenticator and no auth interceptor breaks that cycle by
 * construction rather than by a flag someone has to remember to set.
 */
@Singleton
class RefreshClientImpl @Inject constructor(
    moshi: Moshi,
) : RefreshClient {

    private val client = OkHttpClient.Builder()
        .retryOnConnectionFailure(true)
        .build()

    private val requestAdapter = moshi.adapter(RefreshRequest::class.java)
    private val responseAdapter = moshi.adapter(RefreshResponse::class.java)

    @JsonClass(generateAdapter = true)
    internal data class RefreshRequest(val refreshToken: String)

    @JsonClass(generateAdapter = true)
    internal data class RefreshResponse(
        val accessToken: String,
        val refreshToken: String? = null,
    )

    override suspend fun refresh(refreshToken: String): RefreshClient.Tokens? {
        val body = requestAdapter.toJson(RefreshRequest(refreshToken))
            .toRequestBody(JSON)

        val request = Request.Builder()
            .url("${BuildConfig.API_BASE_URL}v1/auth/refresh")
            .post(body)
            // Native clients have no cookie jar, so the token goes in a header.
            // The web client uses an httpOnly cookie for the same value.
            .header("X-Refresh-Token", refreshToken)
            .build()

        return try {
            client.newCall(request).execute().use { response ->
                // 401 means the token is spent, revoked, or the family was
                // invalidated by a reuse. All three mean "sign in again", and
                // returning null is what tells TokenStore to clear it.
                if (!response.isSuccessful) return null

                val payload = response.body?.string() ?: return null
                val parsed = responseAdapter.fromJson(payload) ?: return null

                RefreshClient.Tokens(
                    accessToken = parsed.accessToken,
                    refreshToken = parsed.refreshToken,
                )
            }
        } catch (e: IOException) {
            // A network failure is not a revoked token. Returning null here
            // would sign the user out every time they walked into a lift, so
            // rethrow and let the caller's retry handle it.
            throw e
        }
    }

    private companion object {
        val JSON = "application/json; charset=utf-8".toMediaType()
    }
}
