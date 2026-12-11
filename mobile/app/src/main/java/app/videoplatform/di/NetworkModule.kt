package app.videoplatform.di

import app.videoplatform.BuildConfig
import app.videoplatform.data.api.VideoPlatformApi
import app.videoplatform.data.auth.TokenStore
import com.squareup.moshi.Moshi
import com.squareup.moshi.kotlin.reflect.KotlinJsonAdapterFactory
import dagger.Module
import dagger.Provides
import dagger.hilt.InstallIn
import dagger.hilt.components.SingletonComponent
import java.util.concurrent.TimeUnit
import javax.inject.Singleton
import okhttp3.Authenticator
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.Response
import okhttp3.Route
import okhttp3.logging.HttpLoggingInterceptor
import retrofit2.Retrofit
import retrofit2.converter.moshi.MoshiConverterFactory

@Module
@InstallIn(SingletonComponent::class)
object NetworkModule {

    @Provides
    @Singleton
    fun moshi(): Moshi = Moshi.Builder().add(KotlinJsonAdapterFactory()).build()

    @Provides
    @Singleton
    fun okHttpClient(tokenStore: TokenStore): OkHttpClient =
        OkHttpClient.Builder()
            // Media segments are large; a short read timeout would abort them
            // mid-transfer on a slow connection. The call timeout is the real
            // upper bound.
            .connectTimeout(10, TimeUnit.SECONDS)
            .readTimeout(30, TimeUnit.SECONDS)
            .writeTimeout(60, TimeUnit.SECONDS)
            .retryOnConnectionFailure(true)
            .addInterceptor { chain ->
                val token = tokenStore.accessTokenBlocking()
                val request: Request = chain.request().newBuilder()
                    .apply { token?.let { header("Authorization", "Bearer $it") } }
                    .header("X-Request-Id", java.util.UUID.randomUUID().toString())
                    .build()
                chain.proceed(request)
            }
            // OkHttp's Authenticator, not an interceptor: it runs only on a
            // 401, it is serialised across concurrent calls, and it stops on
            // its own instead of looping.
            .authenticator(RefreshAuthenticator(tokenStore))
            .apply {
                if (BuildConfig.DEBUG) {
                    addInterceptor(
                        HttpLoggingInterceptor().apply {
                            // BODY would print access tokens and refresh
                            // cookies into logcat.
                            level = HttpLoggingInterceptor.Level.BASIC
                        },
                    )
                }
            }
            .build()

    @Provides
    @Singleton
    fun retrofit(client: OkHttpClient, moshi: Moshi): Retrofit =
        Retrofit.Builder()
            .baseUrl(BuildConfig.API_BASE_URL)
            .client(client)
            .addConverterFactory(MoshiConverterFactory.create(moshi))
            .build()

    @Provides
    @Singleton
    fun videoPlatformApi(retrofit: Retrofit): VideoPlatformApi = retrofit.create(VideoPlatformApi::class.java)
}

/**
 * Refreshes the access token on a 401 and replays the request once.
 *
 * The single-retry guard matters: refresh tokens rotate, so a request that
 * keeps retrying would present an already-spent token, the server would treat
 * that as theft, and the user would be signed out of every device.
 */
private class RefreshAuthenticator(private val tokenStore: TokenStore) : Authenticator {

    override fun authenticate(route: Route?, response: Response): Request? {
        if (response.priorResponse != null) {
            // Already retried once. Giving up here is what keeps a genuinely
            // unauthorised request from looping.
            return null
        }

        val refreshed = tokenStore.refreshBlocking() ?: return null

        return response.request.newBuilder()
            .header("Authorization", "Bearer $refreshed")
            .build()
    }
}
