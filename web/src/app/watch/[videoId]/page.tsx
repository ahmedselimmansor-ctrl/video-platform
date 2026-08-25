'use client';

import { use, useCallback } from 'react';

import { VideoPlayer, type PlaybackBeacon } from '@/components/player/video-player';
import { apiFetch } from '@/lib/api/client';
import { usePlaybackInfo, useSaveProgress, useSetReaction, useVideo } from '@/lib/api/queries';
import { formatCount, formatRelativeTime } from '@/lib/utils';

export default function WatchPage({ params }: { params: Promise<{ videoId: string }> }) {
  const { videoId } = use(params);

  const video = useVideo(videoId);
  const playback = usePlaybackInfo(videoId);
  const saveProgress = useSaveProgress(videoId);
  const setReaction = useSetReaction(videoId);

  const onProgress = useCallback(
    (positionMs: number, durationMs: number) => {
      saveProgress.mutate({ positionMs, durationMs });
    },
    [saveProgress],
  );

  /**
   * Playback telemetry.
   *
   * Fire-and-forget, and failures are swallowed on purpose: telemetry must
   * never interrupt playback, and the player already batches these into
   * ten-second windows so one lost beacon is a rounding error.
   */
  const onBeacon = useCallback(
    (beacon: PlaybackBeacon) => {
      void apiFetch(`/v1/videos/${videoId}/view`, {
        method: 'PUT',
        body: { ...beacon, eventId: crypto.randomUUID() },
        keepalive: true,
      }).catch(() => undefined);
    },
    [videoId],
  );

  if (video.isPending || playback.isPending) {
    return <WatchSkeleton />;
  }

  if (video.isError || playback.isError) {
    return (
      <div className="mx-auto max-w-3xl px-4 py-24 text-center">
        <p className="text-lg font-medium">This video is not available.</p>
      </div>
    );
  }

  if (!playback.data.playable) {
    return (
      <div className="mx-auto max-w-3xl px-4 py-24 text-center">
        <p className="text-lg font-medium">
          {playback.data.denialReason ?? 'This video is not available.'}
        </p>
      </div>
    );
  }

  const stats = video.data.stats;

  return (
    <div className="mx-auto grid w-full max-w-[1600px] gap-6 px-4 py-6 lg:grid-cols-[1fr_400px]">
      <div className="flex flex-col gap-4">
        <VideoPlayer
          videoId={videoId}
          hlsManifestUrl={playback.data.hlsManifestUrl}
          posterUrl={video.data.thumbnailUrl ?? undefined}
          onProgress={onProgress}
          onBeacon={onBeacon}
        />

        <h1 className="text-xl font-semibold leading-tight">{video.data.title}</h1>

        <div className="flex flex-wrap items-center gap-4 text-sm text-muted-foreground">
          <span>
            {stats ? formatCount(stats.viewCount) : '—'} views
            {/* Counters are eventually consistent. When the counter service is
                unreachable we show the last known value and say so, rather than
                silently presenting a stale number as current. */}
            {video.data.statsStale && <span className="ml-1 text-xs">(updating)</span>}
          </span>
          <time dateTime={video.data.publishedAt ?? undefined}>
            {formatRelativeTime(video.data.publishedAt)}
          </time>

          <div className="ml-auto flex items-center gap-2">
            <button
              type="button"
              onClick={() => setReaction.mutate('like')}
              className="rounded-full bg-secondary px-4 py-2 text-sm font-medium text-secondary-foreground"
            >
              Like {stats ? formatCount(stats.likeCount) : ''}
            </button>
            <button
              type="button"
              onClick={() => setReaction.mutate('dislike')}
              className="rounded-full bg-secondary px-4 py-2 text-sm font-medium text-secondary-foreground"
            >
              Dislike
            </button>
          </div>
        </div>

        {video.data.description && (
          <div className="rounded-xl bg-muted p-4 text-sm whitespace-pre-wrap">
            {video.data.description}
          </div>
        )}
      </div>

      <aside aria-label="Up next" className="flex flex-col gap-4">
        <h2 className="text-sm font-medium">Up next</h2>
      </aside>
    </div>
  );
}

function WatchSkeleton() {
  return (
    <div className="mx-auto grid w-full max-w-[1600px] gap-6 px-4 py-6 lg:grid-cols-[1fr_400px]">
      <div className="flex flex-col gap-4">
        <div className="aspect-video w-full animate-pulse rounded-lg bg-muted" />
        <div className="h-6 w-3/4 animate-pulse rounded bg-muted" />
        <div className="h-4 w-1/3 animate-pulse rounded bg-muted" />
      </div>
    </div>
  );
}
