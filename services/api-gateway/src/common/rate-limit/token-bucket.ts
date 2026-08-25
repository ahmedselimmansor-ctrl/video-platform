/**
 * Token-bucket rate limiter backed by a single Redis Lua script.
 *
 * Why a token bucket and not a fixed window: a fixed window lets a client spend
 * its whole allowance at 11:59:59 and the next allowance at 12:00:00 — 2x the
 * limit across one second, exactly at the boundary an attacker will find. The
 * bucket refills continuously, so the worst case burst is the bucket size.
 *
 * Why Lua: read-decide-write from many pods is a lost-update race. Two pods that
 * both read 1 remaining token both allow the request. Redis runs a script
 * atomically, so the check and the decrement cannot interleave.
 */
import Redis from 'ioredis';

/**
 * KEYS[1] = bucket key
 * ARGV[1] = capacity (max tokens)
 * ARGV[2] = refill rate (tokens per second)
 * ARGV[3] = now (milliseconds)
 * ARGV[4] = requested tokens
 *
 * Returns: { allowed, remaining, resetAfterMs }
 */
const TOKEN_BUCKET_SCRIPT = `
local key       = KEYS[1]
local capacity  = tonumber(ARGV[1])
local rate      = tonumber(ARGV[2])
local now       = tonumber(ARGV[3])
local requested = tonumber(ARGV[4])

local bucket = redis.call('HMGET', key, 'tokens', 'updated_at')
local tokens = tonumber(bucket[1])
local updated_at = tonumber(bucket[2])

-- A first-time caller starts with a full bucket, so a legitimate burst on a
-- fresh session is not punished.
if tokens == nil then
  tokens = capacity
  updated_at = now
end

-- Refill for the elapsed time, capped at capacity. Time is supplied by the
-- caller rather than read from Redis so the script stays deterministic and
-- replica-safe.
local elapsed = math.max(0, now - updated_at) / 1000
tokens = math.min(capacity, tokens + (elapsed * rate))

local allowed = 0
if tokens >= requested then
  allowed = 1
  tokens = tokens - requested
end

-- TTL is twice the time to refill from empty: long enough that state survives
-- an idle gap, short enough that abandoned keys expire on their own instead of
-- accumulating one per IP forever.
local ttl = math.ceil((capacity / rate) * 2)
redis.call('HMSET', key, 'tokens', tokens, 'updated_at', now)
redis.call('EXPIRE', key, ttl)

local reset_after = 0
if allowed == 0 then
  reset_after = math.ceil(((requested - tokens) / rate) * 1000)
end

return { allowed, math.floor(tokens), reset_after }
`;

export interface RateLimitPolicy {
  /** Maximum burst size. */
  readonly capacity: number;
  /** Sustained rate, in tokens per second. */
  readonly refillPerSecond: number;
}

export interface RateLimitResult {
  readonly allowed: boolean;
  readonly remaining: number;
  readonly limit: number;
  /** Milliseconds until the request would be allowed. Zero when allowed. */
  readonly resetAfterMs: number;
  /** True when Redis was unreachable and the request was let through. */
  readonly failedOpen: boolean;
}

export class TokenBucket {
  private scriptSha: string | null = null;

  constructor(private readonly redis: Redis) {}

  /**
   * Consumes tokens for a key.
   *
   * On a Redis failure this **fails open**. That is a deliberate trade: a
   * limiter that fails closed converts a cache blip into a total outage, and
   * the thing we are protecting against (abuse) is far less costly than the
   * thing failing closed causes (everyone locked out).
   */
  async consume(key: string, policy: RateLimitPolicy, tokens = 1): Promise<RateLimitResult> {
    try {
      const [allowed, remaining, resetAfterMs] = await this.evaluate(key, policy, tokens);

      return {
        allowed: allowed === 1,
        remaining,
        limit: policy.capacity,
        resetAfterMs,
        failedOpen: false,
      };
    } catch {
      return {
        allowed: true,
        remaining: policy.capacity,
        limit: policy.capacity,
        resetAfterMs: 0,
        failedOpen: true,
      };
    }
  }

  /**
   * Runs the script via EVALSHA, falling back to EVAL when Redis has not seen
   * it yet. Shipping the script body on every call would waste bandwidth on the
   * single hottest path in the gateway.
   */
  private async evaluate(
    key: string,
    policy: RateLimitPolicy,
    tokens: number,
  ): Promise<[number, number, number]> {
    const args = [
      String(policy.capacity),
      String(policy.refillPerSecond),
      String(Date.now()),
      String(tokens),
    ];

    if (this.scriptSha) {
      try {
        return (await this.redis.evalsha(this.scriptSha, 1, key, ...args)) as [number, number, number];
      } catch (error) {
        // NOSCRIPT means the script was evicted, e.g. after a Redis restart.
        // Anything else is a real failure and must propagate to fail-open.
        if (!isNoScriptError(error)) {
          throw error;
        }
        this.scriptSha = null;
      }
    }

    const result = (await this.redis.eval(TOKEN_BUCKET_SCRIPT, 1, key, ...args)) as [
      number,
      number,
      number,
    ];
    // Cache the digest opportunistically; a failure here only costs bandwidth.
    this.redis
      .script('LOAD', TOKEN_BUCKET_SCRIPT)
      .then((sha) => {
        this.scriptSha = sha as string;
      })
      .catch(() => undefined);

    return result;
  }
}

function isNoScriptError(error: unknown): boolean {
  return error instanceof Error && error.message.includes('NOSCRIPT');
}

/**
 * The policies from docs/01-system-design.md#rate-limiting.
 *
 * Capacity is the burst; refill is the sustained rate. Uploads get a capacity
 * of 10 against a refill of roughly 10/hour, because a creator queueing several
 * files at once is normal behaviour, not abuse.
 */
export const POLICIES = {
  anonymous: { capacity: 60, refillPerSecond: 1 },
  authenticated: { capacity: 600, refillPerSecond: 10 },
  upload: { capacity: 10, refillPerSecond: 10 / 3600 },
  write: { capacity: 60, refillPerSecond: 1 },
  search: { capacity: 120, refillPerSecond: 2 },
} as const satisfies Record<string, RateLimitPolicy>;

export type PolicyName = keyof typeof POLICIES;
