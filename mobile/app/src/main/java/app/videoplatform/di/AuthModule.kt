package app.videoplatform.di

import app.videoplatform.data.auth.RefreshClient
import app.videoplatform.data.auth.RefreshClientImpl
import dagger.Binds
import dagger.Module
import dagger.hilt.InstallIn
import dagger.hilt.components.SingletonComponent
import javax.inject.Singleton

/**
 * Binds the refresh client.
 *
 * An interface binding rather than a direct injection so TokenStore depends on
 * the contract, not on an OkHttp implementation — which is what lets its
 * rotation logic be unit-tested without a network.
 */
@Module
@InstallIn(SingletonComponent::class)
abstract class AuthModule {

    @Binds
    @Singleton
    abstract fun bindRefreshClient(impl: RefreshClientImpl): RefreshClient
}
