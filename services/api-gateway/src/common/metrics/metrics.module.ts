import {
  CallHandler,
  Controller,
  ExecutionContext,
  Get,
  Global,
  Header,
  Injectable,
  Module,
  NestInterceptor,
  VERSION_NEUTRAL,
} from '@nestjs/common';
import { APP_INTERCEPTOR } from '@nestjs/core';
import { ApiExcludeController } from '@nestjs/swagger';
import type { Request, Response } from 'express';
import { collectDefaultMetrics, Counter, Gauge, Histogram, Registry } from 'prom-client';
import { Observable, tap } from 'rxjs';

import { Public } from '../auth';
import { SkipRateLimit } from '../rate-limit/rate-limit.guard';

/**
 * Prometheus metrics for the gateway.
 *
 * The HPA scales this deployment on request rate rather than CPU — see
 * docs/01-system-design.md#scaling — and this is what publishes it. Without it
 * the autoscaler reads nothing, logs "unable to fetch metrics", and silently
 * falls back to the CPU guardrail. That failure is invisible until the day a
 * traffic spike is not absorbed.
 *
 * Metric names and labels match the Go services deliberately, so one
 * Prometheus query covers the whole fleet regardless of language.
 */
@Injectable()
export class MetricsService {
  readonly registry = new Registry();

  private readonly requests: Counter<'method' | 'route' | 'status'>;
  private readonly duration: Histogram<'method' | 'route'>;
  private readonly inFlight: Gauge<string>;

  constructor() {
    this.registry.setDefaultLabels({ service: 'api-gateway' });

    this.requests = new Counter({
      name: 'http_requests_total',
      help: 'Total HTTP requests, by method, route and status class.',
      labelNames: ['method', 'route', 'status'],
      registers: [this.registry],
    });

    this.duration = new Histogram({
      name: 'http_request_duration_seconds',
      help: 'HTTP request latency.',
      labelNames: ['method', 'route'],
      // Matched to the documented budgets: the watch path targets a 200ms p99,
      // so the resolution that matters is below that. The library defaults are
      // too coarse to see it.
      buckets: [0.005, 0.01, 0.025, 0.05, 0.1, 0.2, 0.5, 1, 2.5, 5],
      registers: [this.registry],
    });

    this.inFlight = new Gauge({
      name: 'http_requests_in_flight',
      help: 'Requests currently being served.',
      registers: [this.registry],
    });

    // Event-loop lag and heap usage. On a Node service the first question
    // during an incident is whether the loop is blocked, and nothing else
    // answers it.
    collectDefaultMetrics({ register: this.registry });
  }

  observe(method: string, route: string, status: number, seconds: number): void {
    this.requests.inc({ method, route, status: statusClass(status) });
    this.duration.observe({ method, route }, seconds);
  }

  enter(): void {
    this.inFlight.inc();
  }

  leave(): void {
    this.inFlight.dec();
  }
}

/**
 * Buckets to 2xx/4xx/5xx.
 *
 * The exact code is in the logs. In metrics it multiplies series count for no
 * analytical gain — nobody alerts on 502 versus 504, they alert on "5xx".
 */
function statusClass(status: number): string {
  if (status >= 500) return '5xx';
  if (status >= 400) return '4xx';
  if (status >= 300) return '3xx';
  return '2xx';
}

/**
 * Reads the matched route pattern off the Express request.
 *
 * Express does not type `route`, so it arrives as `any`. Narrowing it here
 * keeps the unsafe access in one place instead of letting it spread through
 * the interceptor, and guarantees the label is always a bounded string — an
 * unmatched request carries an attacker-controlled URL, and labelling with it
 * would let anyone create unlimited time series.
 */
function routePattern(request: Request): string {
  const route: unknown = (request as { route?: unknown }).route;
  if (typeof route === 'object' && route !== null && 'path' in route) {
    const path: unknown = (route).path;
    if (typeof path === 'string' && path.length > 0) {
      return path;
    }
  }
  return 'unmatched';
}

const EXCLUDED_PATHS = new Set(['/healthz', '/readyz', '/metrics']);

@Injectable()
export class MetricsInterceptor implements NestInterceptor {
  constructor(private readonly metrics: MetricsService) {}

  intercept(context: ExecutionContext, next: CallHandler): Observable<unknown> {
    if (context.getType() !== 'http') {
      return next.handle();
    }

    const request = context.switchToHttp().getRequest<Request>();
    const response = context.switchToHttp().getResponse<Response>();

    // Probes and the scrape itself are excluded, matching the Go services.
    // Kubernetes hits /healthz and /readyz every few seconds on every replica
    // and Prometheus scrapes every 15s; counting them would make the request
    // rate the HPA reads mostly self-inflicted traffic, and the more replicas
    // it added the higher that floor would climb.
    if (EXCLUDED_PATHS.has(request.path)) {
      return next.handle();
    }

    // An interceptor runs after route resolution, which is the whole reason
    // this is an interceptor and not middleware: req.route.path is the pattern
    // ("/videos/:videoId"), and middleware would only ever see the concrete
    // URL. Labelling with the concrete path would mint a series per video and
    // take Prometheus down — the classic cardinality explosion.
    const route = routePattern(request);
    const started = process.hrtime.bigint();

    this.metrics.enter();

    return next.handle().pipe(
      tap({
        finalize: () => {
          this.metrics.leave();
          const seconds = Number(process.hrtime.bigint() - started) / 1e9;
          this.metrics.observe(request.method, route, response.statusCode, seconds);
        },
      }),
    );
  }
}

@ApiExcludeController()
// VERSION_NEUTRAL keeps this at /metrics. PodMonitoring scrapes that exact
// path, and a versioned /v1/metrics would be scraped as a 404 forever.
@Controller({ version: VERSION_NEUTRAL })
export class MetricsController {
  constructor(private readonly metrics: MetricsService) {}

  @Get('metrics')
  @Public()
  // Prometheus scrapes every 15s from every replica; counting that against the
  // per-IP bucket would starve real traffic of quota.
  @SkipRateLimit()
  @Header('Content-Type', 'text/plain; version=0.0.4; charset=utf-8')
  async scrape(): Promise<string> {
    return this.metrics.registry.metrics();
  }
}

@Global()
@Module({
  providers: [MetricsService, { provide: APP_INTERCEPTOR, useClass: MetricsInterceptor }],
  controllers: [MetricsController],
  exports: [MetricsService],
})
export class MetricsModule {}
