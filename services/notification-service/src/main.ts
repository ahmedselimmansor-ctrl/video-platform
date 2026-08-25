import { Module } from '@nestjs/common';
import { ConfigModule, ConfigService } from '@nestjs/config';
import { NestFactory } from '@nestjs/core';
import Redis from 'ioredis';
import { Logger, LoggerModule } from 'nestjs-pino';

import { NotificationConsumer } from './consumer/notification.consumer';
import { HealthController } from './health.controller';
import { RealtimeGateway } from './realtime/realtime.gateway';

@Module({
  imports: [
    ConfigModule.forRoot({ isGlobal: true, cache: true }),
    LoggerModule.forRoot({
      pinoHttp: {
        messageKey: 'message',
        autoLogging: { ignore: (req) => req.url === '/healthz' || req.url === '/readyz' },
      },
    }),
  ],
  controllers: [HealthController],
  providers: [
    {
      provide: Redis,
      inject: [ConfigService],
      useFactory: (config: ConfigService) =>
        new Redis(config.get<string>('REDIS_URL', 'redis://localhost:6379'), {
          maxRetriesPerRequest: 3,
        }),
    },
    RealtimeGateway,
    NotificationConsumer,
  ],
})
class AppModule {}

async function bootstrap(): Promise<void> {
  const app = await NestFactory.create(AppModule, { bufferLogs: true });
  const config = app.get(ConfigService);
  app.useLogger(app.get(Logger));

  // Kubernetes sends SIGTERM then SIGKILLs after the grace period. The hooks
  // are what close Pub/Sub subscriptions so in-flight messages get nacked and
  // redelivered rather than waiting out their ack deadline.
  app.enableShutdownHooks();

  const port = config.get<number>('HTTP_PORT', 8089);
  await app.listen(port, '0.0.0.0');
}

void bootstrap();
