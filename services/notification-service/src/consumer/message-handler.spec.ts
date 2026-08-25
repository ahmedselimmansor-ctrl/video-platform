import {
  createMessageHandler,
  decideOnFailure,
  PermanentError,
  type MessageLike,
} from './message-handler';

function message(body: string): MessageLike & { acked: boolean; nacked: boolean } {
  const m = {
    data: Buffer.from(body, 'utf8'),
    acked: false,
    nacked: false,
    ack() {
      m.acked = true;
    },
    nack() {
      m.nacked = true;
    },
  };
  return m;
}

const logger = { error: jest.fn(), debug: jest.fn() };

beforeEach(() => {
  logger.error.mockClear();
});

describe('decideOnFailure', () => {
  it('acks a parse failure', () => {
    // The bytes will not change on redelivery, so retrying only delays the DLQ.
    expect(decideOnFailure(new SyntaxError('Unexpected token'))).toBe('ack');
  });

  it('acks an explicitly permanent failure', () => {
    expect(decideOnFailure(new PermanentError('video was deleted'))).toBe('ack');
  });

  it('nacks anything else', () => {
    // Assuming permanence by default would silently discard events on the
    // first unexpected error.
    expect(decideOnFailure(new Error('ECONNREFUSED'))).toBe('nack');
    expect(decideOnFailure(new TypeError('undefined is not a function'))).toBe('nack');
    expect(decideOnFailure('a thrown string')).toBe('nack');
  });
});

describe('createMessageHandler', () => {
  it('acks after a successful handle', async () => {
    const handle = jest.fn().mockResolvedValue(undefined);
    const onMessage = createMessageHandler({ subscriptionId: 'test-sub', logger, handle });

    const m = message(JSON.stringify({ video_id: 'v1', status: 'ready' }));
    await expect(onMessage(m)).resolves.toBe('ack');

    expect(handle).toHaveBeenCalledWith({ video_id: 'v1', status: 'ready' });
    expect(m.acked).toBe(true);
    expect(m.nacked).toBe(false);
  });

  it('acks a malformed payload without invoking the handler', async () => {
    const handle = jest.fn();
    const onMessage = createMessageHandler({ subscriptionId: 'test-sub', logger, handle });

    const m = message('{ this is not json');
    await expect(onMessage(m)).resolves.toBe('ack');

    // A poison message that keeps retrying blocks the subscription and
    // eventually fills the DLQ with the same event over and over.
    expect(handle).not.toHaveBeenCalled();
    expect(m.acked).toBe(true);
    expect(logger.error).toHaveBeenCalled();
  });

  it('nacks a transient failure so Pub/Sub redelivers', async () => {
    const handle = jest.fn().mockRejectedValue(new Error('video-service unavailable'));
    const onMessage = createMessageHandler({ subscriptionId: 'test-sub', logger, handle });

    const m = message(JSON.stringify({ video_id: 'v1' }));
    await expect(onMessage(m)).resolves.toBe('nack');

    // Acking here would drop the notification with no trace of it anywhere.
    expect(m.nacked).toBe(true);
    expect(m.acked).toBe(false);
  });

  it('acks a permanent failure rather than looping', async () => {
    const handle = jest.fn().mockRejectedValue(new PermanentError('video was deleted'));
    const onMessage = createMessageHandler({ subscriptionId: 'test-sub', logger, handle });

    const m = message(JSON.stringify({ video_id: 'gone' }));
    await expect(onMessage(m)).resolves.toBe('ack');

    expect(m.acked).toBe(true);
    expect(m.nacked).toBe(false);
  });

  it('never both acks and nacks the same message', async () => {
    // Doing both is undefined behaviour in the client library and produces
    // duplicate delivery that is extremely hard to trace back.
    for (const [body, handler] of [
      [JSON.stringify({ ok: true }), jest.fn().mockResolvedValue(undefined)],
      [JSON.stringify({ ok: true }), jest.fn().mockRejectedValue(new Error('boom'))],
      ['not json', jest.fn()],
    ] as const) {
      const m = message(body);
      await createMessageHandler({ subscriptionId: 'test-sub', logger, handle: handler })(m);
      expect(m.acked && m.nacked).toBe(false);
      expect(m.acked || m.nacked).toBe(true);
    }
  });

  it('handles a synchronously-throwing handler', async () => {
    const handle = jest.fn(() => {
      throw new Error('sync boom');
    });
    const onMessage = createMessageHandler({ subscriptionId: 'test-sub', logger, handle });

    const m = message(JSON.stringify({ ok: true }));
    await expect(onMessage(m)).resolves.toBe('nack');
    expect(m.nacked).toBe(true);
  });
});
