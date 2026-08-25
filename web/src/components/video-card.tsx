import Image from 'next/image';
import Link from 'next/link';

import type { VideoSummary } from '@/lib/api/queries';
import { cn, formatCount, formatDuration, formatRelativeTime } from '@/lib/utils';

interface VideoCardProps {
  video: VideoSummary;
  /** Only the first row of the first page should be eager and high-priority. */
  priority?: boolean;
  className?: string;
}

export function VideoCard({ video, priority = false, className }: VideoCardProps) {
  const duration = video.durationMs ? formatDuration(video.durationMs) : null;

  return (
    <article className={cn('group flex flex-col gap-3', className)}>
      <Link
        href={`/watch/${video.videoId}`}
        className="relative block overflow-hidden rounded-xl bg-muted focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
      >
        {/* A fixed aspect ratio reserves the space before the image loads,
            so the grid does not reflow as thumbnails arrive. That reflow is
            most of a bad CLS score on a feed page. */}
        <div className="relative aspect-video w-full">
          {video.thumbnailUrl ? (
            <Image
              src={video.thumbnailUrl}
              alt=""
              fill
              sizes="(max-width: 640px) 100vw, (max-width: 1024px) 50vw, 25vw"
              className="object-cover transition-transform duration-200 group-hover:scale-[1.02]"
              priority={priority}
              loading={priority ? 'eager' : 'lazy'}
            />
          ) : (
            <div className="flex h-full w-full items-center justify-center text-xs text-muted-foreground">
              Processing…
            </div>
          )}
        </div>

        {duration && (
          <span className="absolute bottom-2 right-2 rounded bg-black/80 px-1.5 py-0.5 text-xs font-medium text-white tabular-nums">
            {duration}
          </span>
        )}
      </Link>

      <div className="flex flex-col gap-1">
        <h3 className="line-clamp-2 text-sm font-medium leading-snug">
          <Link href={`/watch/${video.videoId}`} className="hover:underline">
            {video.title}
          </Link>
        </h3>

        <p className="text-xs text-muted-foreground">
          {video.viewCount !== undefined && (
            <>
              {formatCount(video.viewCount)} views
              <span aria-hidden="true"> · </span>
            </>
          )}
          {/* The machine-readable timestamp stays in the DOM so assistive tech
              and crawlers get the real date, not "3 days ago". */}
          <time dateTime={video.publishedAt ?? undefined}>
            {formatRelativeTime(video.publishedAt)}
          </time>
        </p>
      </div>
    </article>
  );
}

export function VideoCardSkeleton() {
  return (
    <div className="flex flex-col gap-3" aria-hidden="true">
      <div className="aspect-video w-full animate-pulse rounded-xl bg-muted" />
      <div className="flex flex-col gap-2">
        <div className="h-4 w-4/5 animate-pulse rounded bg-muted" />
        <div className="h-3 w-2/5 animate-pulse rounded bg-muted" />
      </div>
    </div>
  );
}
