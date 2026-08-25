'use client';

import {
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
} from '@tanstack/react-query';

import { ApiError, apiFetch } from './client';

export interface VideoSummary {
  videoId: string;
  ownerId: string;
  title: string;
  thumbnailUrl: string | null;
  durationMs: number | null;
  publishedAt: string | null;
  viewCount?: number;
}

export interface VideoDetail extends VideoSummary {
  description: string | null;
  status: string;
  visibility: string;
  renditions: string[];
  stats: { viewCount: number; likeCount: number; dislikeCount: number } | null;
  statsStale: boolean;
}

export interface PlaybackInfo {
  hlsManifestUrl: string;
  dashManifestUrl: string;
  storyboardVttUrl: string | null;
  playable: boolean;
  denialReason?: string;
}

export interface FeedPage {
  items: VideoSummary[];
  nextCursor: string | null;
  degraded?: boolean;
}

export interface SearchPage {
  query: string;
  items: VideoSummary[];
  degraded?: boolean;
  reason?: string;
}

export const queryKeys = {
  video: (id: string) => ['video', id] as const,
  playback: (id: string) => ['playback', id] as const,
  homeFeed: () => ['feed', 'home'] as const,
  subscriptionFeed: () => ['feed', 'subscriptions'] as const,
  channelVideos: (handle: string) => ['channel', handle, 'videos'] as const,
  search: (query: string) => ['search', query] as const,
};

export function useVideo(videoId: string) {
  return useQuery({
    queryKey: queryKeys.video(videoId),
    queryFn: () => apiFetch<VideoDetail>(`/v1/videos/${videoId}`),
    // Metadata changes rarely; counters come with their own staleness flag.
    staleTime: 60_000,
  });
}

export function usePlaybackInfo(videoId: string) {
  return useQuery({
    queryKey: queryKeys.playback(videoId),
    queryFn: () => apiFetch<PlaybackInfo>(`/v1/videos/${videoId}/playback`),
    // Signed URLs expire after an hour. Refetching well before that keeps a
    // long watch session from losing playback mid-video.
    staleTime: 30 * 60_000,
    retry: (failureCount, error) =>
      error instanceof ApiError ? error.isRetryable && failureCount < 3 : failureCount < 3,
  });
}

/**
 * Full-text search.
 *
 * Disabled for an empty query rather than fetching and discarding: the search
 * page renders before anything is typed, and a request per keystroke on an
 * empty box would be a request per page view for nothing. Debouncing lives in
 * the page, so the key changes once the typing settles rather than on every
 * character.
 */
export function useSearch(query: string) {
  return useQuery({
    queryKey: queryKeys.search(query),
    queryFn: ({ signal }) =>
      apiFetch<SearchPage>(`/v1/search?q=${encodeURIComponent(query)}&limit=30`, { signal }),
    enabled: query.trim().length > 0,
    // Results for a given query barely move, and a viewer refining a search
    // often returns to a previous one. Serving that from cache makes the back
    // button instant.
    staleTime: 60_000,
  });
}

export function useHomeFeed() {
  return useInfiniteQuery({
    queryKey: queryKeys.homeFeed(),
    queryFn: ({ pageParam }) => {
      const params = new URLSearchParams({ limit: '20' });
      if (pageParam) params.set('cursor', pageParam);
      return apiFetch<FeedPage>(`/v1/feed/home?${params}`);
    },
    initialPageParam: '',
    getNextPageParam: (lastPage) => lastPage.nextCursor ?? undefined,
    staleTime: 30_000,
  });
}

export function useSubscriptionFeed() {
  return useInfiniteQuery({
    queryKey: queryKeys.subscriptionFeed(),
    queryFn: ({ pageParam }) => {
      const params = new URLSearchParams({ limit: '20' });
      if (pageParam) params.set('cursor', pageParam);
      return apiFetch<FeedPage>(`/v1/feed/subscriptions?${params}`);
    },
    initialPageParam: '',
    getNextPageParam: (lastPage) => lastPage.nextCursor ?? undefined,
  });
}

/**
 * Sets a reaction, optimistically.
 *
 * A like is set membership, so the server call is idempotent and a rollback is
 * a plain revert — which is what makes optimism safe here. The button has to
 * respond instantly; waiting for a round trip to fill in a heart feels broken.
 */
export function useSetReaction(videoId: string) {
  const queryClient = useQueryClient();

  return useMutation({
    mutationFn: (reaction: 'like' | 'dislike' | 'none') =>
      apiFetch(`/v1/videos/${videoId}/reaction`, { method: 'PUT', body: { type: reaction } }),

    onMutate: async (reaction) => {
      await queryClient.cancelQueries({ queryKey: queryKeys.video(videoId) });
      const previous = queryClient.getQueryData<VideoDetail>(queryKeys.video(videoId));

      queryClient.setQueryData<VideoDetail>(queryKeys.video(videoId), (current) => {
        if (!current?.stats) return current;
        const delta = reaction === 'like' ? 1 : reaction === 'none' ? -1 : 0;
        return {
          ...current,
          stats: { ...current.stats, likeCount: Math.max(0, current.stats.likeCount + delta) },
        };
      });

      return { previous };
    },

    onError: (_error, _reaction, context) => {
      if (context?.previous) {
        queryClient.setQueryData(queryKeys.video(videoId), context.previous);
      }
    },

    onSettled: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.video(videoId) });
    },
  });
}

/**
 * Saves the watch position.
 *
 * Deliberately silent: this fires every ten seconds during playback, and a
 * failed checkpoint should never produce a toast. The worst case is resuming a
 * few seconds earlier than expected.
 */
export function useSaveProgress(videoId: string) {
  return useMutation({
    mutationFn: ({ positionMs, durationMs }: { positionMs: number; durationMs: number }) =>
      apiFetch(`/v1/videos/${videoId}/progress`, {
        method: 'PUT',
        body: { positionMs, durationMs },
      }),
    retry: false,
    onError: () => undefined,
  });
}
