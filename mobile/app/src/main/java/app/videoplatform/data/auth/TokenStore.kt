package app.videoplatform.data.auth

import android.content.Context
import androidx.datastore.preferences.core.edit
import androidx.datastore.preferences.core.stringPreferencesKey
import androidx.datastore.preferences.preferencesDataStore
import dagger.hilt.android.qualifiers.ApplicationContext
import java.util.concurrent.locks.ReentrantLock
import javax.inject.Inject
import javax.inject.Singleton
import kotlin.concurrent.withLock
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.runBlocking

private val Context.authDataStore by preferencesDataStore(name = "video_platform_auth")

/**
 * Holds the token pair and performs refresh.
 *
 * The access token is kept in memory only: it lives fifteen minutes and
 * persisting it would put a bearer credential on disk for no benefit. The
 * refresh token is persisted, because signing the user out on every app restart
 * is not a reasonable trade.
 */
@Singleton
class TokenStore @Inject constructor(
    @ApplicationContext private val context: Context,
    private val refreshClient: RefreshClient,
) {

    private val refreshTokenKey = stringPreferencesKey("refresh_token")

    @Volatile
    private var accessToken: String? = null

    /**
     * Serialises refresh across concurrent 401s.
     *
     * Refresh tokens rotate: without this lock, five parallel requests failing
     * at once would fire five refreshes, four would present an already-spent
     * token, the server would read that as theft, and the whole family would be
     * revoked — signing the user out for opening a screen.
     */
    private val refreshLock = ReentrantLock()

    fun accessTokenBlocking(): String? = accessToken

    suspend fun setTokens(access: String, refresh: String?) {
        accessToken = access
        if (refresh != null) {
            context.authDataStore.edit { it[refreshTokenKey] = refresh }
        }
    }

    suspend fun clear() {
        accessToken = null
        context.authDataStore.edit { it.remove(refreshTokenKey) }
    }

    suspend fun refreshToken(): String? =
        context.authDataStore.data.first()[refreshTokenKey]

    /**
     * Called from OkHttp's Authenticator, which runs on a background thread and
     * has no coroutine scope — hence runBlocking rather than a suspend
     * function.
     */
    fun refreshBlocking(): String? = refreshLock.withLock {
        runBlocking {
            val stored = refreshToken() ?: return@runBlocking null

            val result = refreshClient.refresh(stored) ?: run {
                // The refresh token is spent or revoked. Clearing it sends the
                // user to sign-in rather than leaving them in a retry loop.
                clear()
                return@runBlocking null
            }

            setTokens(result.accessToken, result.refreshToken)
            result.accessToken
        }
    }
}

/** Isolated so refresh does not recurse through the authenticated client. */
interface RefreshClient {
    data class Tokens(val accessToken: String, val refreshToken: String?)

    /** Returns null when the token is spent, revoked, or the user is gone. */
    suspend fun refresh(refreshToken: String): Tokens?
}
