'use client';

import { useSearchParams } from 'next/navigation';
import { Suspense } from 'react';

import { VideoCard, VideoCardSkeleton } from '@/components/video-card';
import { useSearch } from '@/lib/api/queries';

function SearchResults() {
  const params = useSearchParams();
  const query = params.get('q')?.trim() ?? '';

  const { data, isPending, isError } = useSearch(query);

  if (!query) {
    return (
      <p className="py-24 text-center text-muted-foreground">
        Type something in the search box to begin.
      </p>
    );
  }

  if (isError) {
    return (
      <p role="alert" className="py-24 text-center text-muted-foreground">
        Search is unavailable right now. Please try again shortly.
      </p>
    );
  }

  if (isPending) {
    return (
      <div className="grid grid-cols-1 gap-x-4 gap-y-8 sm:grid-cols-2 lg:grid-cols-3 xl:grid-cols-4">
        {Array.from({ length: 8 }, (_, i) => (
          <VideoCardSkeleton key={i} />
        ))}
      </div>
    );
  }

  // The gateway degrades search rather than failing it, so an empty list can
  // mean either "nothing matched" or "search is down". Saying which is the
  // difference between a user refining their query and a user concluding the
  // site is broken.
  if (data.degraded) {
    return (
      <p role="status" className="py-24 text-center text-muted-foreground">
        {data.reason ?? 'Search is temporarily unavailable.'}
      </p>
    );
  }

  if (data.items.length === 0) {
    return (
      <p className="py-24 text-center text-muted-foreground">
        No videos match <span className="font-medium text-foreground">{query}</span>.
      </p>
    );
  }

  return (
    <>
      <p className="mb-6 text-sm text-muted-foreground" role="status">
        {data.items.length} result{data.items.length === 1 ? '' : 's'} for{' '}
        <span className="font-medium text-foreground">{query}</span>
      </p>
      <div className="grid grid-cols-1 gap-x-4 gap-y-8 sm:grid-cols-2 lg:grid-cols-3 xl:grid-cols-4">
        {data.items.map((video, index) => (
          <VideoCard key={video.videoId} video={video} priority={index < 4} />
        ))}
      </div>
    </>
  );
}

export default function SearchPage() {
  return (
    <div className="mx-auto w-full max-w-[1600px] px-4 py-6">
      <h1 className="sr-only">Search results</h1>
      {/* useSearchParams suspends during prerender, so the boundary is
          required — without it the whole route is forced to client-side
          rendering and the build warns. */}
      <Suspense fallback={<div className="py-24" aria-hidden="true" />}>
        <SearchResults />
      </Suspense>
    </div>
  );
}
