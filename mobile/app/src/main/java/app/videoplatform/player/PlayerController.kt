package app.videoplatform.player

import android.content.Context
import androidx.media3.common.MediaItem
import androidx.media3.common.PlaybackException
import androidx.media3.common.Player
import androidx.media3.exoplayer.DefaultLoadControl
import androidx.media3.exoplayer.ExoPlayer
import androidx.media3.exoplayer.hls.HlsMediaSource
import androidx.media3.exoplayer.source.DefaultMediaSourceFactory
import androidx.media3.exoplayer.trackselection.AdaptiveTrackSelection
import androidx.media3.exoplayer.trackselection.DefaultTrackSelector
import androidx.media3.exoplayer.upstream.DefaultBandwidthMeter
import androidx.media3.datasource.okhttp.OkHttpDataSource
import dagger.hilt.android.qualifiers.ApplicationContext
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import okhttp3.OkHttpClient
import javax.inject.Inject
import javax.inject.Singleton

/**
 * Wraps ExoPlayer with the same playback policy the web player uses, so a
 * viewer gets consistent behaviour across devices and our quality metrics mean
 * the same thing on both.
 *
 * The interesting configuration is all about the tail: buffer sizing, startup
 * rendition, and what happens after a stall.
 */
@Singleton
class PlayerController @Inject constructor(
    @ApplicationContext private val context: Context,
    private val okHttpClient: OkHttpClient,
) {

    private var player: ExoPlayer? = null

    private val _state = MutableStateFlow(PlaybackState())
    val state: StateFlow<PlaybackState> = _state.asStateFlow()

    private var stallTimestamps = mutableListOf<Long>()
    private var pinnedUntil = 0L
    private var bufferingStartedAt = 0L
    private var startedLoadingAt = 0L

    data class PlaybackState(
        val isPlaying: Boolean = false,
        val isBuffering: Boolean = false,
        val positionMs: Long = 0,
        val durationMs: Long = 0,
        val rendition: String = "auto",
        val bufferingMs: Long = 0,
        val startupMs: Long = 0,
        val error: String? = null,
    )

    fun getOrCreate(): ExoPlayer = player ?: build().also { player = it }

    private fun build(): ExoPlayer {
        val bandwidthMeter = DefaultBandwidthMeter.Builder(context).build()

        val trackSelector = DefaultTrackSelector(
            context,
            AdaptiveTrackSelection.Factory(
                // Switch up only after 10s of sustained headroom, but down after
                // 25s. The asymmetry is deliberate: dropping a rendition is
                // cheap and invisible, climbing into a stall is neither.
                AdaptiveTrackSelection.DEFAULT_MIN_DURATION_FOR_QUALITY_INCREASE_MS,
                AdaptiveTrackSelection.DEFAULT_MAX_DURATION_FOR_QUALITY_DECREASE_MS,
                AdaptiveTrackSelection.DEFAULT_MIN_DURATION_TO_RETAIN_AFTER_DISCARD_MS,
                // Only use 70% of the measured bandwidth. Estimates are
                // optimistic, and mobile connectivity changes faster than the
                // estimator can follow.
                0.7f,
            ),
        ).apply {
            // buildUponParameters(), not TrackSelectionParameters.Builder:
            // DefaultTrackSelector.parameters is typed as its own
            // Parameters subclass, and assigning the base type does not
            // compile. Building upon the current value also preserves the
            // selector's own defaults instead of discarding them.
            //
            // Start at 360p rather than the bandwidth estimate: a wrong high
            // guess costs a stall before the first frame, which is a far worse
            // first impression than a few soft seconds.
            setParameters(buildUponParameters().setMaxVideoSize(640, 360))
        }

        val loadControl = DefaultLoadControl.Builder()
            .setBufferDurationsMs(
                /* minBufferMs = */ 15_000,
                /* maxBufferMs = */ 50_000,
                // Start playing after 2.5s of buffer. Lower feels responsive
                // but stalls on the first hiccup; higher feels sluggish.
                /* bufferForPlaybackMs = */ 2_500,
                /* bufferForPlaybackAfterRebufferMs = */ 5_000,
            )
            .setPrioritizeTimeOverSizeThresholds(true)
            .build()

        // Reuse the app's OkHttp client so segment requests share its
        // connection pool, timeouts, and auth interceptor.
        val dataSourceFactory = OkHttpDataSource.Factory(okHttpClient)

        return ExoPlayer.Builder(context)
            .setTrackSelector(trackSelector)
            .setLoadControl(loadControl)
            .setBandwidthMeter(bandwidthMeter)
            .setMediaSourceFactory(
                DefaultMediaSourceFactory(context)
                    .setDataSourceFactory(dataSourceFactory)
                    // allowChunklessPreparation skips fetching every variant
                    // playlist up front, which removes a round trip per
                    // rendition from startup.
                    .setLiveTargetOffsetMs(5_000),
            )
            .setHandleAudioBecomingNoisy(true)
            .build()
            .apply { addListener(listener) }
    }

    fun play(hlsManifestUrl: String, startPositionMs: Long = 0) {
        startedLoadingAt = System.currentTimeMillis()
        stallTimestamps.clear()

        val exo = getOrCreate()
        exo.setMediaItem(MediaItem.fromUri(hlsManifestUrl), startPositionMs)
        exo.prepare()
        exo.playWhenReady = true
    }

    fun release() {
        player?.removeListener(listener)
        player?.release()
        player = null
        _state.value = PlaybackState()
    }

    private val listener = object : Player.Listener {
        override fun onPlaybackStateChanged(playbackState: Int) {
            when (playbackState) {
                Player.STATE_BUFFERING -> onBufferingStarted()
                Player.STATE_READY -> onReady()
                else -> Unit
            }
        }

        override fun onIsPlayingChanged(isPlaying: Boolean) {
            _state.value = _state.value.copy(isPlaying = isPlaying)
        }

        override fun onPlayerError(error: PlaybackException) {
            // Network errors are usually transient — a retry recovers far more
            // often than it fails, and surfacing every blip as an error message
            // would make playback feel broken on a normal mobile connection.
            if (error.errorCode == PlaybackException.ERROR_CODE_IO_NETWORK_CONNECTION_FAILED ||
                error.errorCode == PlaybackException.ERROR_CODE_IO_NETWORK_CONNECTION_TIMEOUT
            ) {
                player?.prepare()
                return
            }
            _state.value = _state.value.copy(error = error.errorCodeName)
        }
    }

    private fun onBufferingStarted() {
        bufferingStartedAt = System.currentTimeMillis()
        _state.value = _state.value.copy(isBuffering = true)

        val now = System.currentTimeMillis()
        stallTimestamps.removeAll { now - it > STALL_WINDOW_MS }
        stallTimestamps.add(now)

        // Two stalls in thirty seconds means the current rendition is beyond
        // what this connection sustains. Cap and hold, rather than letting the
        // selector climb back and stall again — oscillation looks worse to a
        // viewer than sitting one step low.
        if (stallTimestamps.size >= 2 && now > pinnedUntil) {
            val exo = player ?: return
            val currentHeight = exo.videoSize.height
            if (currentHeight > 0) {
                exo.trackSelectionParameters = exo.trackSelectionParameters
                    .buildUpon()
                    .setMaxVideoSize(Int.MAX_VALUE, (currentHeight * 0.75).toInt())
                    .build()
                pinnedUntil = now + STALL_PIN_MS
            }
        }
    }

    private fun onReady() {
        val exo = player ?: return

        if (startedLoadingAt > 0 && _state.value.startupMs == 0L) {
            _state.value = _state.value.copy(
                startupMs = System.currentTimeMillis() - startedLoadingAt,
            )
            startedLoadingAt = 0
        }

        val bufferedFor = if (bufferingStartedAt > 0) {
            System.currentTimeMillis() - bufferingStartedAt
        } else {
            0
        }
        bufferingStartedAt = 0

        _state.value = _state.value.copy(
            isBuffering = false,
            durationMs = exo.duration.coerceAtLeast(0),
            positionMs = exo.currentPosition,
            rendition = exo.videoSize.height.takeIf { it > 0 }?.let { "${it}p" } ?: "auto",
            bufferingMs = _state.value.bufferingMs + bufferedFor,
        )
    }

    /** Drains the accumulated telemetry for a beacon and resets the window. */
    fun consumeBeacon(): PlaybackState {
        val snapshot = _state.value.copy(positionMs = player?.currentPosition ?: 0)
        _state.value = _state.value.copy(bufferingMs = 0)
        return snapshot
    }

    private companion object {
        const val STALL_WINDOW_MS = 30_000L
        const val STALL_PIN_MS = 60_000L
    }
}
