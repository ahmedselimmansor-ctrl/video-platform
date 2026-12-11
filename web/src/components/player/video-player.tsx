'use client';

import Hls, { type ErrorData, type Events } from 'hls.js';
import { useCallback, useEffect, useRef, useState } from 'react';

import { usePlayerStore } from '@/stores/player-store';

export interface VideoPlayerProps {
  videoId: string;
  hlsManifestUrl: string;
  posterUrl?: string;
  /** Resume point from the viewer's watch history. */
  startPositionMs?: number;
  onProgress?: (positionMs: number, durationMs: number) => void;
  onBeacon?: (beacon: PlaybackBeacon) => void;
}

export interface PlaybackBeacon {
  videoId: string;
  watchMs: number;
  positionMs: number;
  rendition: string;
  bufferingMs: number;
  startupMs: number;
}

/**
 * Startup rendition.
 *
 * Deliberately not the bandwidth estimate. A wrong high guess costs a stall
 * before the first frame, and a stall is a far worse first impression than four
 * seconds of soft picture. hls.js measures real throughput over the first few
 * segments and takes over from there.
 */
const START_LEVEL_HEIGHT = 360;

/** How often playback position is checkpointed. */
const PROGRESS_INTERVAL_MS = 10_000;

/**
 * Two stalls inside this window pin the player one rendition lower.
 * Oscillating between renditions looks worse than sitting one step down.
 */
const STALL_WINDOW_MS = 30_000;
const STALL_PIN_MS = 60_000;

export function VideoPlayer({
  videoId,
  hlsManifestUrl,
  posterUrl,
  startPositionMs = 0,
  onProgress,
  onBeacon,
}: VideoPlayerProps) {
  const videoRef = useRef<HTMLVideoElement>(null);
  const hlsRef = useRef<Hls | null>(null);

  const [error, setError] = useState<string | null>(null);
  const setRendition = usePlayerStore((s) => s.setRendition);
  const setBuffering = usePlayerStore((s) => s.setBuffering);

  // Telemetry accumulators live in refs, not state: they change several times a
  // second and re-rendering the player for a counter would be wasteful.
  const metrics = useRef({
    startupMs: 0,
    bufferingMs: 0,
    watchMs: 0,
    stallTimestamps: [] as number[],
    pinnedUntil: 0,
    loadStartedAt: 0,
    bufferingStartedAt: 0,
  });

  const emitBeacon = useCallback(() => {
    const video = videoRef.current;
    if (!video || !onBeacon) return;

    onBeacon({
      videoId,
      watchMs: Math.round(metrics.current.watchMs),
      positionMs: Math.round(video.currentTime * 1000),
      rendition: usePlayerStore.getState().rendition,
      bufferingMs: Math.round(metrics.current.bufferingMs),
      startupMs: Math.round(metrics.current.startupMs),
    });

    // Reset the accumulators so each beacon reports an interval rather than a
    // running total the server would have to difference.
    metrics.current.watchMs = 0;
    metrics.current.bufferingMs = 0;
  }, [videoId, onBeacon]);

  useEffect(() => {
    const video = videoRef.current;
    if (!video) return;

    metrics.current.loadStartedAt = performance.now();

    // Safari on iOS has no MSE, so hls.js cannot run there — but it plays HLS
    // natively, which is why both paths exist.
    if (!Hls.isSupported()) {
      if (video.canPlayType('application/vnd.apple.mpegurl')) {
        video.src = hlsManifestUrl;
        return;
      }
      setError('This browser cannot play HLS video.');
      return;
    }

    const hls = new Hls({
      startLevel: -1,
      // Forward buffer target. Deep enough to ride out a bad thirty seconds of
      // connectivity, shallow enough not to waste a cellular data allowance on
      // video the viewer may never reach.
      maxBufferLength: 30,
      maxMaxBufferLength: 60,
      backBufferLength: 10,
      // Cap what a single fragment retry costs before ABR steps down.
      fragLoadingMaxRetry: 3,
      fragLoadingRetryDelay: 500,
      manifestLoadingMaxRetry: 3,
      enableWorker: true,
      lowLatencyMode: false,
    });

    hlsRef.current = hls;
    hls.loadSource(hlsManifestUrl);
    hls.attachMedia(video);

    hls.on(Hls.Events.MANIFEST_PARSED, (_event: Events.MANIFEST_PARSED, data) => {
      metrics.current.startupMs = performance.now() - metrics.current.loadStartedAt;

      const startIndex = data.levels.findIndex((level) => level.height === START_LEVEL_HEIGHT);
      if (startIndex >= 0) {
        hls.startLevel = startIndex;
      }

      if (startPositionMs > 0) {
        video.currentTime = startPositionMs / 1000;
      }
    });

    hls.on(Hls.Events.LEVEL_SWITCHED, (_event, data) => {
      const level = hls.levels[data.level];
      if (level) {
        setRendition(`${level.height}p`);
      }
    });

    hls.on(Hls.Events.ERROR, (_event: Events.ERROR, data: ErrorData) => {
      if (!data.fatal) {
        return;
      }

      // Fatal errors are recoverable more often than not: a network error means
      // retry the load, a media error means flush and re-append. Tearing the
      // player down on the first fatal event throws away a session that would
      // usually have survived.
      switch (data.type) {
        case Hls.ErrorTypes.NETWORK_ERROR:
          hls.startLoad();
          break;
        case Hls.ErrorTypes.MEDIA_ERROR:
          hls.recoverMediaError();
          break;
        default:
          hls.destroy();
          setError('Playback failed. Please reload the page.');
      }
    });

    return () => {
      hls.destroy();
      hlsRef.current = null;
    };
  }, [hlsManifestUrl, startPositionMs, setRendition]);

  // Buffering, stall handling, and the watch-time accumulator.
  useEffect(() => {
    const video = videoRef.current;
    if (!video) return;

    let lastTick = performance.now();

    const onWaiting = () => {
      setBuffering(true);
      metrics.current.bufferingStartedAt = performance.now();

      const now = Date.now();
      const recent = metrics.current.stallTimestamps.filter((t) => now - t < STALL_WINDOW_MS);
      recent.push(now);
      metrics.current.stallTimestamps = recent;

      // Two stalls in thirty seconds means the current rendition is beyond what
      // this connection can sustain. Step down and hold, rather than letting
      // ABR climb straight back and stall again.
      const hls = hlsRef.current;
      if (recent.length >= 2 && hls && now > metrics.current.pinnedUntil) {
        const target = Math.max(0, hls.currentLevel - 1);
        hls.currentLevel = target;
        hls.autoLevelCapping = target;
        metrics.current.pinnedUntil = now + STALL_PIN_MS;

        window.setTimeout(() => {
          if (hlsRef.current) {
            hlsRef.current.autoLevelCapping = -1;
          }
        }, STALL_PIN_MS);
      }
    };

    const onPlaying = () => {
      setBuffering(false);
      if (metrics.current.bufferingStartedAt > 0) {
        metrics.current.bufferingMs += performance.now() - metrics.current.bufferingStartedAt;
        metrics.current.bufferingStartedAt = 0;
      }
      lastTick = performance.now();
    };

    const onTimeUpdate = () => {
      const now = performance.now();
      // Accumulate wall-clock time only while actually playing, so a paused tab
      // does not inflate watch time.
      if (!video.paused && !video.seeking) {
        metrics.current.watchMs += now - lastTick;
      }
      lastTick = now;
    };

    video.addEventListener('waiting', onWaiting);
    video.addEventListener('playing', onPlaying);
    video.addEventListener('timeupdate', onTimeUpdate);

    return () => {
      video.removeEventListener('waiting', onWaiting);
      video.removeEventListener('playing', onPlaying);
      video.removeEventListener('timeupdate', onTimeUpdate);
    };
  }, [setBuffering]);

  // Progress checkpoints and batched beacons.
  useEffect(() => {
    const interval = window.setInterval(() => {
      const video = videoRef.current;
      if (!video || video.paused) return;

      onProgress?.(Math.round(video.currentTime * 1000), Math.round(video.duration * 1000));
      emitBeacon();
    }, PROGRESS_INTERVAL_MS);

    // Flush on unload so the last partial interval is not lost. visibilitychange
    // rather than beforeunload: phone browsers frequently never fire the latter.
    const flush = () => {
      if (document.visibilityState === 'hidden') {
        emitBeacon();
      }
    };
    document.addEventListener('visibilitychange', flush);

    return () => {
      window.clearInterval(interval);
      document.removeEventListener('visibilitychange', flush);
      emitBeacon();
    };
  }, [onProgress, emitBeacon]);

  if (error) {
    return (
      <div className="flex aspect-video w-full items-center justify-center rounded-lg bg-neutral-900 text-sm text-neutral-300">
        {error}
      </div>
    );
  }

  return (
    <video
      ref={videoRef}
      className="aspect-video w-full rounded-lg bg-black"
      poster={posterUrl}
      controls
      playsInline
      // Metadata only: preloading segments for a video the viewer may not watch
      // wastes their bandwidth and our CDN egress.
      preload="metadata"
    />
  );
}
