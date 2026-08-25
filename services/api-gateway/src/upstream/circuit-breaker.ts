import { Logger } from '@nestjs/common';

/**
 * Circuit breaker for outbound calls, matching the Go implementation in
 * services/pkg/breaker.
 *
 * Retries amplify load on a struggling dependency. The breaker bounds that:
 * once a dependency is clearly unhealthy we stop calling it and return a
 * degraded response immediately, which is both faster for the user and kinder
 * to the thing that is already failing.
 */
export type BreakerState = 'closed' | 'open' | 'half_open';

export interface BreakerOptions {
  readonly name: string;
  /** Recent results the failure ratio is computed over. */
  readonly window?: number;
  readonly failureRatio?: number;
  /** Avoids tripping on a handful of unlucky calls at low traffic. */
  readonly minSamples?: number;
  readonly openForMs?: number;
}

export class CircuitOpenError extends Error {
  constructor(name: string) {
    super(`circuit breaker open for ${name}`);
    this.name = 'CircuitOpenError';
  }
}

export class CircuitBreaker {
  private readonly logger = new Logger(CircuitBreaker.name);

  private readonly window: number;
  private readonly failureRatio: number;
  private readonly minSamples: number;
  private readonly openForMs: number;

  private state: BreakerState = 'closed';
  private results: boolean[] = [];
  private openedAt = 0;
  private probing = false;

  constructor(private readonly options: BreakerOptions) {
    this.window = options.window ?? 30;
    this.failureRatio = options.failureRatio ?? 0.5;
    this.minSamples = options.minSamples ?? 10;
    this.openForMs = options.openForMs ?? 10_000;
  }

  currentState(): BreakerState {
    this.refresh();
    return this.state;
  }

  /**
   * Runs `fn` unless the circuit is open.
   *
   * `fallback`, when supplied, turns an open circuit into a degraded response
   * rather than an error — which is what the home feed does when the
   * recommendation service is down.
   */
  async run<T>(fn: () => Promise<T>, fallback?: () => T | Promise<T>): Promise<T> {
    this.refresh();

    if (this.state === 'open' || (this.state === 'half_open' && this.probing)) {
      if (fallback) {
        return fallback();
      }
      throw new CircuitOpenError(this.options.name);
    }

    const isProbe = this.state === 'half_open';
    if (isProbe) {
      this.probing = true;
    }

    try {
      const result = await fn();
      this.record(true, isProbe);
      return result;
    } catch (error) {
      this.record(false, isProbe);
      if (fallback) {
        this.logger.warn({
          msg: 'upstream failed, serving degraded response',
          upstream: this.options.name,
          error: (error as Error).message,
        });
        return fallback();
      }
      throw error;
    }
  }

  private record(success: boolean, wasProbe: boolean): void {
    if (wasProbe) {
      this.probing = false;
      if (success) {
        // One good probe is enough: the dependency is answering again.
        this.transition('closed');
        this.results = [];
      } else {
        this.transition('open');
        this.openedAt = Date.now();
      }
      return;
    }

    this.results.push(!success);
    if (this.results.length > this.window) {
      this.results.shift();
    }

    if (this.state === 'closed' && this.results.length >= this.minSamples) {
      const failures = this.results.filter(Boolean).length;
      if (failures / this.results.length >= this.failureRatio) {
        this.transition('open');
        this.openedAt = Date.now();
      }
    }
  }

  private refresh(): void {
    if (this.state === 'open' && Date.now() - this.openedAt >= this.openForMs) {
      this.transition('half_open');
      this.probing = false;
    }
  }

  private transition(to: BreakerState): void {
    if (this.state === to) {
      return;
    }
    this.logger.log({
      msg: 'circuit breaker state change',
      upstream: this.options.name,
      from: this.state,
      to,
    });
    this.state = to;
  }
}
