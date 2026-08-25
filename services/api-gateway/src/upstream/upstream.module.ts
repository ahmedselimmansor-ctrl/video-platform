import { Global, Module } from '@nestjs/common';
import { ConfigService } from '@nestjs/config';

import { CircuitBreaker } from './circuit-breaker';
import { UpstreamClient } from './upstream.client';

export const VIDEO_UPSTREAM = Symbol('VIDEO_UPSTREAM');
export const UPLOAD_UPSTREAM = Symbol('UPLOAD_UPSTREAM');
export const ENGAGEMENT_UPSTREAM = Symbol('ENGAGEMENT_UPSTREAM');
export const FEED_UPSTREAM = Symbol('FEED_UPSTREAM');
export const RECOMMENDATION_UPSTREAM = Symbol('RECOMMENDATION_UPSTREAM');
export const SEARCH_UPSTREAM = Symbol('SEARCH_UPSTREAM');

/**
 * Per-upstream deadlines, from docs/04-api-contracts.md#deadlines.
 *
 * These are budgets, not timeouts-as-an-afterthought: the watch page has a
 * 200ms p99 budget in total, and each hop gets a slice of it. A call that
 * cannot finish inside its slice is worth abandoning, because its answer would
 * arrive after the page has already had to render without it.
 */
const DEADLINES = {
  video: 250,
  upload: 1000,
  engagement: 150,
  feed: 400,
  recommendation: 300,
  // Search runs a full-text query against Postgres. Slower than the read paths
  // above by nature, and a user typing a query is waiting on it deliberately
  // rather than watching a page render — so it gets a longer slice than the
  // feed does.
  search: 500,
} as const;

function upstreamFactory(name: keyof typeof DEADLINES, envKey: string, fallbackUrl: string) {
  return {
    inject: [ConfigService],
    useFactory: (config: ConfigService) =>
      new UpstreamClient({
        name,
        baseUrl: config.get<string>(envKey, fallbackUrl),
        timeoutMs: DEADLINES[name],
        breaker: new CircuitBreaker({ name }),
      }),
  };
}

@Global()
@Module({
  providers: [
    { provide: VIDEO_UPSTREAM, ...upstreamFactory('video', 'VIDEO_SERVICE_URL', 'http://localhost:8082') },
    { provide: UPLOAD_UPSTREAM, ...upstreamFactory('upload', 'UPLOAD_SERVICE_URL', 'http://localhost:8083') },
    {
      provide: ENGAGEMENT_UPSTREAM,
      ...upstreamFactory('engagement', 'ENGAGEMENT_SERVICE_URL', 'http://localhost:8085'),
    },
    { provide: FEED_UPSTREAM, ...upstreamFactory('feed', 'FEED_SERVICE_URL', 'http://localhost:8086') },
    {
      provide: RECOMMENDATION_UPSTREAM,
      ...upstreamFactory('recommendation', 'RECOMMENDATION_SERVICE_URL', 'http://localhost:8087'),
    },
    { provide: SEARCH_UPSTREAM, ...upstreamFactory('search', 'SEARCH_SERVICE_URL', 'http://localhost:8088') },
  ],
  exports: [
    VIDEO_UPSTREAM,
    UPLOAD_UPSTREAM,
    ENGAGEMENT_UPSTREAM,
    FEED_UPSTREAM,
    RECOMMENDATION_UPSTREAM,
    SEARCH_UPSTREAM,
  ],
})
export class UpstreamModule {}
