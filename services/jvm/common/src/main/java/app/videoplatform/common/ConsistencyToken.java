package app.videoplatform.common;

import java.time.Instant;
import java.util.Base64;
import java.util.Optional;

/**
 * A client-held marker of "I have seen at least this write".
 *
 * <p>Eventual consistency is invisible to other viewers but obvious to the
 * author: editing your own video title and seeing the old one is a bug report.
 * Forcing strong reads for everyone to fix that would put a cross-region
 * round trip in front of a million viewers who do not care.
 *
 * <p>So a write returns its commit point as an opaque token, the client echoes
 * it on subsequent reads, and the server upgrades just those reads to strong.
 * One user pays for consistency; everyone else keeps the cached path. See
 * docs/01-system-design.md#the-read-your-writes-exception.
 */
public record ConsistencyToken(Instant commitTimestamp, String shardHint) {

    private static final Base64.Encoder ENCODER = Base64.getUrlEncoder().withoutPadding();
    private static final Base64.Decoder DECODER = Base64.getUrlDecoder();

    public static ConsistencyToken of(Instant commitTimestamp) {
        return new ConsistencyToken(commitTimestamp, "");
    }

    /** Opaque on the wire so the encoding can change without breaking clients. */
    public String encode() {
        String raw = commitTimestamp.toEpochMilli() + ":" + (shardHint == null ? "" : shardHint);
        return ENCODER.encodeToString(raw.getBytes(java.nio.charset.StandardCharsets.UTF_8));
    }

    /**
     * Decodes a token, returning empty for anything malformed.
     *
     * <p>A bad token must never fail the request: it comes from a client, and
     * the worst case of ignoring it is one slightly stale read.
     */
    public static Optional<ConsistencyToken> decode(String encoded) {
        if (encoded == null || encoded.isBlank()) {
            return Optional.empty();
        }
        try {
            String raw = new String(DECODER.decode(encoded), java.nio.charset.StandardCharsets.UTF_8);
            int colon = raw.indexOf(':');
            if (colon < 0) {
                return Optional.empty();
            }
            long millis = Long.parseLong(raw.substring(0, colon));
            return Optional.of(new ConsistencyToken(Instant.ofEpochMilli(millis), raw.substring(colon + 1)));
        } catch (IllegalArgumentException e) {
            return Optional.empty();
        }
    }

    /**
     * Whether a cache entry written at {@code cachedAt} is new enough to answer
     * a read carrying this token.
     */
    public boolean isSatisfiedBy(Instant cachedAt) {
        return cachedAt != null && !cachedAt.isBefore(commitTimestamp);
    }
}
