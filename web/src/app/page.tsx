'use client';

import { useEffect, useRef } from 'react';

import { VideoCard, VideoCardSkeleton } from '@/components/video-card';
import { useHomeFeed } from '@/lib/api/queries';

export default function HomePage() {
  const { data, isPending, isError, fetchNextPage, hasNextPage, isFetchingNextPage } =
    useHomeFeed();

  const sentinelRef = useRef<HTMLDivElement>(null);

  // Infinite scroll via IntersectionObserver rather than a scroll listener:
  // scroll handlers fire dozens of times a second and force layout to read
  // offsets, which is exactly the wrong thing to do while a video is playing.
  useEffect(() => {
    const sentinel = sentinelRef.current;
    if (!sentinel || !hasNextPage) return;

    const observer = new IntersectionObserver(
      (entries) => {
        if (entries[0]?.isIntersecting && !isFetchingNextPage) {
          void fetchNextPage();
        }
      },
      // Start loading before the sentinel is visible so the next row is ready
      // by the time the viewer reaches it.
      { rootMargin: '600px' },
    );

    observer.observe(sentinel);
    return () => observer.disconnect();
  }, [hasNextPage, isFetchingNextPage, fetchNextPage]);

  const degraded = data?.pages.some((page) => page.degraded) ?? false;

  return (
    <div className="mx-auto w-full max-w-[1600px] px-4 py-6">
      <h1 className="sr-only">Home</h1>

      {degraded && (
        // The feed is a suggestion, so it degrades rather than failing — but
        // silently serving a worse feed would make the product look broken for
        // no visible reason.
        <p
          role="status"
          className="mb-4 rounded-lg border border-border bg-muted px-4 py-2 text-sm text-muted-foreground"
        >
          Showing popular videos — personalised recommendations are temporarily unavailable.
        </p>
      )}

      {isError ? (
        <ErrorState />
      ) : (
        <div className="grid grid-cols-1 gap-x-4 gap-y-8 sm:grid-cols-2 lg:grid-cols-3 xl:grid-cols-4">
          {isPending
            ? Array.from({ length: 12 }, (_, i) => <VideoCardSkeleton key={i} />)
            : data.pages.flatMap((page, pageIndex) =>
                page.items.map((video, index) => (
                  <VideoCard
                    key={video.videoId}
                    video={video}
                    priority={pageIndex === 0 && index < 4}
                  />
                )),
              )}

          {isFetchingNextPage &&
            Array.from({ length: 4 }, (_, i) => <VideoCardSkeleton key={`next-${i}`} />)}
        </div>
      )}

      <div ref={sentinelRef} className="h-px" aria-hidden="true" />
    </div>
  );
}

function ErrorState() {
  return (
    <div className="flex flex-col items-center gap-3 py-24 text-center">
      <p className="text-lg font-medium">We could not load your feed.</p>
      <p className="text-sm text-muted-foreground">
        This is usually temporary. Try reloading in a moment.
      </p>
      <button
        type="button"
        onClick={() => window.location.reload()}
        className="mt-2 rounded-md bg-primary px-4 py-2 text-sm font-medium text-primary-foreground"
      >
        Reload
      </button>
    </div>
  );
}
