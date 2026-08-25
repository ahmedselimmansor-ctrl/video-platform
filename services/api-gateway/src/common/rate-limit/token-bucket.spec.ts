import Redis from 'ioredis';

import { POLICIES, TokenBucket } from './token-bucket';

/**
 * These run against a real Redis, not a mock.
 *
 * The whole point of the limiter is that read-decide-write happens atomically
 * inside a Lua script — a mock that does not execute Lua would return the
 * fail-open result for every call and the suite would pass without testing
 * anything. `make infra-up` provides the instance; CI runs it as a service.
 */
const REDIS_URL = process.env.REDIS_TEST_URL ?? 'redis://localhost:6379';

describe('TokenBucket', () => {
  let redis: Redis;
  let bucket: TokenBucket;
  let available = false;

  beforeAll(async () => {
    redis = new Redis(REDIS_URL, {
      lazyConnect: true,
      maxRetriesPerRequest: 1,
      retryStrategy: () => null,
    });
    try {
      await redis.connect();
      await redis.ping();
      available = true;
    } catch {
      // Surfaced loudly rather than silently skipped: a green suite that
      // tested nothing is worse than a red one.
      throw new Error(
        `TokenBucket tests need Redis at ${REDIS_URL}. Run "make infra-up" or set REDIS_TEST_URL.`,
      );
    }
  });

  afterAll(async () => {
    if (available) {
      await redis.quit();
    }
  });

  beforeEach(async () => {
    await redis.flushdb();
    bucket = new TokenBucket(redis);
  });

  it('allows requests up to the bucket capacity', async () => {
    const policy = { capacity: 5, refillPerSecond: 1 };

    for (let i = 0; i < 5; i++) {
      const result = await bucket.consume('test:user-1', policy);
      expect(result.failedOpen).toBe(false);
      expect(result.allowed).toBe(true);
      expect(result.remaining).toBe(4 - i);
    }
  });

  it('rejects once the bucket is empty', async () => {
    const policy = { capacity: 3, refillPerSecond: 0.1 };

    for (let i = 0; i < 3; i++) {
      await bucket.consume('test:user-2', policy);
    }

    const result = await bucket.consume('test:user-2', policy);
    expect(result.allowed).toBe(false);
    expect(result.remaining).toBe(0);
    expect(result.resetAfterMs).toBeGreaterThan(0);
  });

  it('refills over time', async () => {
    const policy = { capacity: 2, refillPerSecond: 10 };
    const key = 'test:user-3';

    await bucket.consume(key, policy);
    await bucket.consume(key, policy);
    expect((await bucket.consume(key, policy)).allowed).toBe(false);

    // 10 tokens/sec means 150ms buys at least one token back.
    await new Promise((resolve) => setTimeout(resolve, 150));
    expect((await bucket.consume(key, policy)).allowed).toBe(true);
  });

  it('never refills above capacity', async () => {
    const policy = { capacity: 5, refillPerSecond: 1000 };
    const key = 'test:user-4';

    await bucket.consume(key, policy);
    await new Promise((resolve) => setTimeout(resolve, 100));

    // 100ms at 1000/s would be 100 tokens without the cap, which would let a
    // client bank an unbounded burst simply by going idle.
    const result = await bucket.consume(key, policy);
    expect(result.remaining).toBeLessThanOrEqual(policy.capacity);
  });

  it('keeps separate buckets per key', async () => {
    const policy = { capacity: 2, refillPerSecond: 0.1 };

    await bucket.consume('test:a', policy);
    await bucket.consume('test:a', policy);
    expect((await bucket.consume('test:a', policy)).allowed).toBe(false);

    // One user exhausting their allowance must not affect anyone else.
    expect((await bucket.consume('test:b', policy)).allowed).toBe(true);
  });

  it('gives a fresh key a full bucket', async () => {
    const result = await bucket.consume('test:brand-new', { capacity: 10, refillPerSecond: 1 });

    // A legitimate burst on a fresh session should not be punished.
    expect(result.allowed).toBe(true);
    expect(result.remaining).toBe(9);
  });

  it('expires idle buckets so keys do not accumulate forever', async () => {
    const policy = { capacity: 10, refillPerSecond: 1 };
    await bucket.consume('test:ttl', policy);

    const ttl = await redis.ttl('test:ttl');
    expect(ttl).toBeGreaterThan(0);
    // Twice the time to refill from empty: survives an idle gap, but an
    // abandoned per-IP key still goes away on its own.
    expect(ttl).toBeLessThanOrEqual(20);
  });

  it('is atomic under concurrent requests', async () => {
    // This is the property a GET/SET pair from many pods gets wrong: both read
    // "1 remaining" and both allow. The Lua script makes it impossible.
    const policy = { capacity: 10, refillPerSecond: 0.01 };
    const key = 'test:concurrent';

    const results = await Promise.all(
      Array.from({ length: 50 }, () => bucket.consume(key, policy)),
    );

    const allowed = results.filter((r) => r.allowed).length;
    expect(allowed).toBe(10);
  });

  it('does not allow a burst across a window boundary', async () => {
    // The bug a fixed window has: spend everything at 11:59:59, spend it all
    // again at 12:00:00. A bucket bounds the burst at its capacity.
    const policy = { capacity: 10, refillPerSecond: 10 };
    const key = 'test:boundary';

    let allowed = 0;
    for (let i = 0; i < 10; i++) {
      if ((await bucket.consume(key, policy)).allowed) allowed++;
    }
    expect(allowed).toBe(10);

    await new Promise((resolve) => setTimeout(resolve, 50));

    let secondRound = 0;
    for (let i = 0; i < 10; i++) {
      if ((await bucket.consume(key, policy)).allowed) secondRound++;
    }
    // 50ms at 10/s is ~0-1 tokens, nowhere near another full allowance.
    expect(secondRound).toBeLessThanOrEqual(2);
  });

  it('applies the documented upload policy', async () => {
    const key = 'test:uploader';

    let allowed = 0;
    for (let i = 0; i < 15; i++) {
      if ((await bucket.consume(key, POLICIES.upload)).allowed) allowed++;
    }

    // 10 queued uploads is normal creator behaviour; the 11th is not.
    expect(allowed).toBe(10);
  });

  it('reports when the request would next be allowed', async () => {
    const policy = { capacity: 1, refillPerSecond: 1 };
    const key = 'test:reset';

    await bucket.consume(key, policy);
    const rejected = await bucket.consume(key, policy);

    expect(rejected.allowed).toBe(false);
    // Roughly one second at 1 token/sec, which is what Retry-After reports.
    expect(rejected.resetAfterMs).toBeGreaterThan(500);
    expect(rejected.resetAfterMs).toBeLessThanOrEqual(1100);
  });

  it('recovers when the script is evicted from the Redis cache', async () => {
    const policy = { capacity: 5, refillPerSecond: 1 };
    await bucket.consume('test:evict', policy);

    // A Redis restart or SCRIPT FLUSH invalidates the cached digest. EVALSHA
    // then fails with NOSCRIPT and the client has to fall back to EVAL.
    await redis.script('FLUSH');

    const result = await bucket.consume('test:evict', policy);
    expect(result.failedOpen).toBe(false);
    expect(result.allowed).toBe(true);
  });

  it('fails open when Redis is unreachable', async () => {
    const brokenRedis = {
      evalsha: jest.fn().mockRejectedValue(new Error('ECONNREFUSED')),
      eval: jest.fn().mockRejectedValue(new Error('ECONNREFUSED')),
      script: jest.fn().mockRejectedValue(new Error('ECONNREFUSED')),
    };
    const failing = new TokenBucket(brokenRedis as unknown as Redis);

    const result = await failing.consume('test:user-5', POLICIES.authenticated);

    // Failing closed would turn a cache blip into a total outage. Abuse is the
    // cheaper failure mode here.
    expect(result.allowed).toBe(true);
    expect(result.failedOpen).toBe(true);
  });
});
