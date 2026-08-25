/**
 * The ack/nack decision for a consumed Pub/Sub message.
 *
 * This is separated from the subscription plumbing because it is the part that
 * silently loses data when it is wrong, and it is worth testing on its own:
 *
 *   ack  — the message is handled, or can never succeed no matter how often it
 *          is retried. Acking a permanently-bad payload is what keeps it from
 *          looping until the DLQ.
 *   nack — the failure is transient. Pub/Sub redelivers with backoff and
 *          eventually dead-letters. Acking here would drop the event silently.
 *
 * Getting these backwards produces two very different bugs: a poison message
 * that retries forever, or an event that vanishes with no trace.
 */

export interface MessageLike {
  readonly data: Buffer | Uint8Array;
  ack(): void;
  nack(): void;
}

export interface HandlerLogger {
  error(payload: Record<string, unknown>): void;
  debug?(payload: Record<string, unknown>): void;
}

export type Decision = 'ack' | 'nack';

/**
 * Decides what to do with a failure.
 *
 * A parse failure is permanent by definition — the bytes will not change on
 * redelivery. Everything else is assumed transient, because assuming the
 * opposite means silently discarding events on the first unexpected error.
 */
export function decideOnFailure(error: unknown): Decision {
  if (error instanceof SyntaxError) {
    return 'ack';
  }
  if (error instanceof PermanentError) {
    return 'ack';
  }
  return 'nack';
}

/** Marks a failure as unfixable by retrying, e.g. a reference to a deleted video. */
export class PermanentError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'PermanentError';
  }
}

export interface HandlerOptions {
  subscriptionId: string;
  logger: HandlerLogger;
  handle: (payload: unknown) => Promise<void> | void;
}

/**
 * Wraps a payload handler into a Pub/Sub message callback.
 *
 * Returns the decision so the behaviour is observable in tests without
 * inspecting mock call order.
 */
export function createMessageHandler(options: HandlerOptions) {
  const { subscriptionId, logger, handle } = options;

  return async function onMessage(message: MessageLike): Promise<Decision> {
    let payload: unknown;

    try {
      payload = JSON.parse(Buffer.from(message.data).toString('utf8'));
    } catch (error) {
      logger.error({
        msg: 'malformed event payload, acking',
        subscriptionId,
        error: (error as Error).message,
      });
      message.ack();
      return 'ack';
    }

    try {
      await handle(payload);
      message.ack();
      return 'ack';
    } catch (error) {
      const decision = decideOnFailure(error);

      logger.error({
        msg: decision === 'ack' ? 'permanent failure, acking' : 'transient failure, nacking',
        subscriptionId,
        error: (error as Error).message,
      });

      if (decision === 'ack') {
        message.ack();
      } else {
        message.nack();
      }
      return decision;
    }
  };
}
