package app.videoplatform.ui.watch

import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import androidx.media3.exoplayer.ExoPlayer
import app.videoplatform.data.api.ProgressRequest
import app.videoplatform.data.api.VideoPlatformApi
import app.videoplatform.data.api.ViewBeaconRequest
import app.videoplatform.player.PlayerController
import dagger.hilt.android.lifecycle.HiltViewModel
import java.util.UUID
import javax.inject.Inject
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch

@HiltViewModel
class WatchViewModel @Inject constructor(
    private val api: VideoPlatformApi,
    private val controller: PlayerController,
) : ViewModel() {

    data class UiState(
        val isLoading: Boolean = true,
        val title: String = "",
        val viewCountLabel: String = "",
        val statsStale: Boolean = false,
        val error: String? = null,
    )

    private val _state = MutableStateFlow(UiState())
    val state: StateFlow<UiState> = _state.asStateFlow()

    /** A session identifier for this watch, used to group beacons. */
    private val sessionId = UUID.randomUUID().toString()
    private var telemetryJob: Job? = null
    private var currentVideoId: String? = null

    val player: ExoPlayer get() = controller.getOrCreate()

    fun load(videoId: String) {
        if (currentVideoId == videoId) return
        currentVideoId = videoId

        viewModelScope.launch {
            _state.value = UiState(isLoading = true)

            try {
                val detail = api.video(videoId)
                val playback = api.playback(videoId)

                if (!playback.playable || playback.hlsManifestUrl == null) {
                    _state.value = UiState(
                        isLoading = false,
                        error = playback.denialReason ?: "This video is not available.",
                    )
                    return@launch
                }

                _state.value = UiState(
                    isLoading = false,
                    title = detail.title,
                    viewCountLabel = "${formatCount(detail.stats?.viewCount ?: 0)} views",
                    statsStale = detail.statsStale,
                )

                controller.play(playback.hlsManifestUrl)
                startTelemetry(videoId)
            } catch (e: Exception) {
                _state.value = UiState(isLoading = false, error = "This video is not available.")
            }
        }
    }

    /**
     * Emits a progress checkpoint and a batched playback beacon every ten
     * seconds.
     *
     * Both are best-effort: telemetry must never interrupt playback, so a
     * failure here is swallowed rather than surfaced. Batching means one lost
     * beacon costs ten seconds of analytics, not a session.
     */
    private fun startTelemetry(videoId: String) {
        telemetryJob?.cancel()
        telemetryJob = viewModelScope.launch {
            while (true) {
                delay(TELEMETRY_INTERVAL_MS)

                val snapshot = controller.consumeBeacon()
                if (!snapshot.isPlaying) continue

                runCatching {
                    api.saveProgress(
                        videoId,
                        ProgressRequest(
                            positionMs = snapshot.positionMs,
                            durationMs = snapshot.durationMs,
                        ),
                    )
                    api.recordView(
                        videoId,
                        ViewBeaconRequest(
                            // Client-generated: this is the dedup key that makes
                            // at-least-once delivery safe to aggregate.
                            eventId = UUID.randomUUID().toString(),
                            sessionId = sessionId,
                            watchMs = TELEMETRY_INTERVAL_MS,
                            positionMs = snapshot.positionMs,
                            rendition = snapshot.rendition,
                            bufferingMs = snapshot.bufferingMs,
                            startupMs = snapshot.startupMs,
                        ),
                    )
                }
            }
        }
    }

    fun pause() {
        controller.getOrCreate().playWhenReady = false
    }

    fun release() {
        telemetryJob?.cancel()
        telemetryJob = null
        controller.release()
        currentVideoId = null
    }

    override fun onCleared() {
        release()
        super.onCleared()
    }

    private fun formatCount(value: Long): String = when {
        value < 1_000 -> value.toString()
        value < 1_000_000 -> "%.1fK".format(value / 1_000.0).removeSuffix(".0K") + "K"
        value < 1_000_000_000 -> "%.1fM".format(value / 1_000_000.0).removeSuffix(".0M") + "M"
        else -> "%.1fB".format(value / 1_000_000_000.0)
    }

    private companion object {
        const val TELEMETRY_INTERVAL_MS = 10_000L
    }
}
