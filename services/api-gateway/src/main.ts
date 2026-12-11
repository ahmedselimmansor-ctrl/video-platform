import { ValidationPipe, VersioningType } from '@nestjs/common';
import { ConfigService } from '@nestjs/config';
import { NestFactory } from '@nestjs/core';
import type { NestExpressApplication } from '@nestjs/platform-express';
import { DocumentBuilder, SwaggerModule } from '@nestjs/swagger';
import cookieParser from 'cookie-parser';
import helmet from 'helmet';
import { Logger } from 'nestjs-pino';

import { AppModule } from './app.module';
import { ProblemExceptionFilter } from './common/problem/problem.filter';

async function bootstrap(): Promise<void> {
  const app = await NestFactory.create<NestExpressApplication>(AppModule, { bufferLogs: true });
  const config = app.get(ConfigService);
  const logger = app.get(Logger);
  app.useLogger(logger);

  // The gateway sits behind the Google load balancer, which appends the real
  // client IP to X-Forwarded-For and strips anything a client tried to inject.
  // Trusting exactly one hop is what makes req.ip meaningful for rate limiting.
  app.set('trust proxy', 1);
  // Bounds Slowloris: a client that opens a connection and dribbles headers
  // holds a socket until this fires.
  app.getHttpServer().headersTimeout = 10_000;
  app.getHttpServer().requestTimeout = 30_000;

  app.use(
    helmet({
      // The API serves JSON, never HTML, so a CSP here protects nothing and
      // only risks breaking the Swagger UI.
      contentSecurityPolicy: false,
      hsts: { maxAge: 31_536_000, includeSubDomains: true, preload: true },
      referrerPolicy: { policy: 'strict-origin-when-cross-origin' },
    }),
  );
  app.use(cookieParser());

  app.enableCors({
    origin: config.get<string>('CORS_ORIGINS', 'http://localhost:3001').split(','),
    // Credentials are needed for the refresh cookie, which means the origin
    // list must stay explicit — a wildcard is rejected by browsers here anyway.
    credentials: true,
    methods: ['GET', 'POST', 'PATCH', 'PUT', 'DELETE', 'OPTIONS'],
    allowedHeaders: [
      'Content-Type',
      'Authorization',
      'Idempotency-Key',
      'X-Request-Id',
      'X-Write-Token',
      'traceparent',
    ],
    exposedHeaders: [
      'X-RateLimit-Limit',
      'X-RateLimit-Remaining',
      'X-RateLimit-Reset',
      'X-Request-Id',
      'X-Write-Token',
      'Retry-After',
    ],
    maxAge: 86_400,
  });

  // URI versioning alone supplies the /v1 prefix.
  //
  // Setting a global prefix of 'v1' as well would add a *second* segment:
  // every route lands at /v1/v1/... and the documented API 404s. Versioning is
  // the one to keep, because it is what makes the documented "/v2 alongside
  // /v1" migration a per-controller annotation rather than a second app.
  //
  // Health endpoints opt out with @Version(VERSION_NEUTRAL) so the Kubernetes
  // probes keep hitting /healthz and /readyz.
  app.enableVersioning({ type: VersioningType.URI, defaultVersion: '1' });

  app.useGlobalPipes(
    new ValidationPipe({
      whitelist: true,
      // Reject unknown properties instead of silently dropping them: a client
      // that misspells a field should hear about it, not wonder why the value
      // had no effect.
      forbidNonWhitelisted: true,
      transform: true,
      transformOptions: { enableImplicitConversion: true },
    }),
  );

  app.useGlobalFilters(new ProblemExceptionFilter());

  if (config.get<string>('ENV') !== 'prod') {
    const openApiConfig = new DocumentBuilder()
      .setTitle('Video Platform API')
      .setDescription('Public API for the Video Platform')
      .setVersion('1.0')
      .addBearerAuth()
      .build();
    SwaggerModule.setup('docs', app, SwaggerModule.createDocument(app, openApiConfig));
  }

  // Kubernetes sends SIGTERM, waits terminationGracePeriodSeconds, then SIGKILLs.
  // Nest's shutdown hooks are what let in-flight requests finish inside that window.
  app.enableShutdownHooks();

  const port = config.get<number>('HTTP_PORT', 3000);
  await app.listen(port, '0.0.0.0');
  logger.log(`api-gateway listening on :${port}`);
}

void bootstrap();
