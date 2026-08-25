import { Logger, type OnModuleInit } from '@nestjs/common';
import { ConfigService } from '@nestjs/config';
import {
  OnGatewayConnection,
  OnGatewayDisconnect,
  WebSocketGateway,
  WebSocketServer,
} from '@nestjs/websockets';
import { createAdapter } from '@socket.io/redis-adapter';
import Redis from 'ioredis';
import { createRemoteJWKSet, jwtVerify } from 'jose';
import { Server, Socket } from 'socket.io';

/**
 * WebSocket fan-out for notifications, live chat, and counter updates.
 *
 * Sockets are pinned to whichever pod the client happened to reach, but events
 * arrive on whichever pod happens to consume the Pub/Sub message. The Redis
 * adapter bridges the two: a pod publishes to a Redis channel and every pod
 * delivers to its own local sockets. Without it, a notification would only ever
 * reach the users connected to the pod that consumed the event.
 */
@WebSocketGateway({
  path: '/v1/ws',
  cors: { origin: true, credentials: true },
  // Start on WebSocket and fall back to polling, rather than the reverse:
  // upgrading costs an extra round trip on every connection.
  transports: ['websocket', 'polling'],
  pingInterval: 25_000,
  pingTimeout: 20_000,
})
export class RealtimeGateway implements OnModuleInit, OnGatewayConnection, OnGatewayDisconnect {
  private readonly logger = new Logger(RealtimeGateway.name);
  private readonly jwks: ReturnType<typeof createRemoteJWKSet>;
  private readonly issuer: string;
  private readonly audience: string;

  @WebSocketServer()
  private server!: Server;

  constructor(
    private readonly config: ConfigService,
    private readonly redis: Redis,
  ) {
    this.issuer = config.getOrThrow<string>('TOKEN_ISSUER');
    this.audience = config.getOrThrow<string>('TOKEN_AUDIENCE');
    this.jwks = createRemoteJWKSet(new URL(config.getOrThrow<string>('JWKS_URL')), {
      cacheMaxAge: 10 * 60 * 1000,
    });
  }

  async onModuleInit(): Promise<void> {
    // The adapter needs its own connections: a subscribed Redis client cannot
    // issue ordinary commands.
    const pub = this.redis.duplicate();
    const sub = this.redis.duplicate();
    this.server.adapter(createAdapter(pub, sub));
    this.logger.log('realtime gateway using the Redis adapter for cross-pod fan-out');
  }

  async handleConnection(client: Socket): Promise<void> {
    // Browsers cannot set headers on a WebSocket upgrade, so the token comes in
    // the handshake. It is verified locally against the cached JWKS, exactly as
    // the HTTP gateway does.
    const token =
      (client.handshake.auth?.token as string | undefined) ??
      (client.handshake.query?.token as string | undefined);

    if (!token) {
      client.disconnect(true);
      return;
    }

    try {
      const { payload } = await jwtVerify(token, this.jwks, {
        issuer: this.issuer,
        audience: this.audience,
        algorithms: ['RS256'],
        clockTolerance: 30,
      });

      const userId = payload.sub;
      if (!userId) {
        client.disconnect(true);
        return;
      }

      client.data.userId = userId;
      // A room per user, not a socket lookup table: a user with a phone and a
      // laptop has two sockets and both should receive the event.
      await client.join(`user:${userId}`);

      client.emit('connected', { userId });
      this.logger.debug({ msg: 'client connected', userId });
    } catch {
      client.disconnect(true);
    }
  }

  handleDisconnect(client: Socket): void {
    this.logger.debug({ msg: 'client disconnected', userId: client.data?.userId });
  }

  /** Delivers to every socket a user has open, on any pod. */
  emitToUser(userId: string, event: string, payload: unknown): void {
    this.server.to(`user:${userId}`).emit(event, payload);
  }

  /** Delivers to everyone watching a live broadcast. */
  emitToBroadcast(broadcastId: string, event: string, payload: unknown): void {
    this.server.to(`broadcast:${broadcastId}`).emit(event, payload);
  }

  connectedCount(): number {
    return this.server?.sockets?.sockets?.size ?? 0;
  }
}
