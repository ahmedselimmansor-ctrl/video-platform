import { Injectable, Logger, type OnModuleDestroy, type OnModuleInit } from '@nestjs/common';
import { ConfigService } from '@nestjs/config';
import { Message, PubSub, Subscription } from '@google-cloud/pubsub';

import { RealtimeGateway } from '../realtime/realtime.gateway';
import { createMessageHandler } from './message-handler';

interface VideoTranscodedEvent {
  video_id: string;
  status: string;
  failure_reason?: string;
}

interface SubscriptionEvent {
  subscriber_id: string;
  channel_id: string;
  channel_handle?: string;
}

interface ReactionEvent {
  video_id: string;
  user_id: string;
  reaction: string;
  previous?: string;
}

/**
 * Consumes platform events and delivers them to connected clients.
 *
 * Backpressure lives in the ReceiveSettings below: a saturated pod stops
 * leasing, the subscription backlog grows, and the HPA scales on backlog rather
 * than CPU. The alternative — accepting everything and buffering — converts a
 * throughput problem into an OOM-kill, which loses the buffer and turns a
 * slowdown into data loss.
 */
@Injectable()
export class NotificationConsumer implements OnModuleInit, OnModuleDestroy {
  private readonly logger = new Logger(NotificationConsumer.name);
  private readonly pubsub: PubSub;
  private readonly subscriptions: Subscription[] = [];

  constructor(
    private readonly config: ConfigService,
    private readonly realtime: RealtimeGateway,
  ) {
    this.pubsub = new PubSub({ projectId: config.get<string>('GCP_PROJECT_ID') });
  }

  onModuleInit(): void {
    this.consume(
      this.config.get<string>('SUB_VIDEO_TRANSCODED', 'video-transcoded-notify-sub'),
      (payload) => this.onVideoTranscoded(payload as VideoTranscodedEvent),
    );
    this.consume(
      this.config.get<string>('SUB_USER_SUBSCRIBED', 'user-subscribed-notify-sub'),
      (payload) => this.onSubscription(payload as SubscriptionEvent),
    );
    this.consume(
      this.config.get<string>('SUB_ENGAGEMENT_REACTION', 'engagement-reaction-notify-sub'),
      (payload) => this.onReaction(payload as ReactionEvent),
    );
  }

  async onModuleDestroy(): Promise<void> {
    // Close listeners before the process exits so in-flight messages are
    // nacked promptly and redelivered to another pod, rather than waiting out
    // their ack deadline.
    await Promise.all(this.subscriptions.map((s) => s.close()));
  }

  private consume(subscriptionId: string, handle: (payload: unknown) => Promise<void> | void): void {
    const subscription = this.pubsub.subscription(subscriptionId, {
      flowControl: {
        maxMessages: Number(this.config.get('PUBSUB_MAX_OUTSTANDING', 100)),
        maxBytes: 32 * 1024 * 1024,
        allowExcessMessages: false,
      },
      ackDeadline: 30,
    });

    // The ack/nack decision lives in message-handler.ts and is unit-tested
    // there: it is the part that silently loses data when it is wrong.
    const onMessage = createMessageHandler({
      subscriptionId,
      logger: this.logger,
      handle,
    });

    subscription.on('message', (message: Message) => {
      void onMessage(message);
    });

    subscription.on('error', (error) => {
      this.logger.error({ msg: 'subscription error', subscriptionId, error: error.message });
    });

    this.subscriptions.push(subscription);
    this.logger.log({ msg: 'consuming subscription', subscriptionId });
  }

  private async onVideoTranscoded(event: VideoTranscodedEvent): Promise<void> {
    if (event.status === 'failed') {
      // The creator gets the concrete reason. "Something went wrong" leaves
      // them with no way to fix the file and re-upload.
      this.realtime.emitToUser(await this.ownerOf(event.video_id), 'notification', {
        kind: 'upload_failed',
        videoId: event.video_id,
        reason: event.failure_reason ?? 'Processing failed.',
      });
      return;
    }

    if (event.status === 'ready') {
      this.realtime.emitToUser(await this.ownerOf(event.video_id), 'notification', {
        kind: 'upload_ready',
        videoId: event.video_id,
      });
    }
  }

  private async onReaction(event: ReactionEvent): Promise<void> {
    // Likes only. The subscription filters dislikes and withdrawals out
    // server-side, but a consumer that would notify on them if the filter were
    // ever loosened is a bad thing to leave lying around — telling a creator
    // someone disliked their video is not a feature.
    if (event.reaction !== 'like') {
      return;
    }

    const owner = await this.ownerOf(event.video_id);
    // Creators do not need telling that they liked their own video.
    if (owner === event.user_id) {
      return;
    }

    this.realtime.emitToUser(owner, 'notification', {
      kind: 'video_liked',
      videoId: event.video_id,
      userId: event.user_id,
    });
  }

  private onSubscription(event: SubscriptionEvent): void {
    this.realtime.emitToUser(event.channel_id, 'notification', {
      kind: 'new_subscriber',
      subscriberId: event.subscriber_id,
    });
  }

  /**
   * Resolves the video's owner.
   *
   * The event carries only the video ID because ownership can change (a channel
   * transfer) and an event that embedded the owner would go stale in the queue.
   */
  private async ownerOf(videoId: string): Promise<string> {
    const baseUrl = this.config.get<string>('VIDEO_SERVICE_URL', 'http://localhost:8082');
    const response = await fetch(`${baseUrl}/v1/videos/${videoId}`, {
      signal: AbortSignal.timeout(2000),
    });
    if (!response.ok) {
      throw new Error(`could not resolve owner of video ${videoId}: HTTP ${response.status}`);
    }
    const video = (await response.json()) as { ownerId: string };
    return video.ownerId;
  }
}
