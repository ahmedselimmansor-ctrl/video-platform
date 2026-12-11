package app.videoplatform.common;

import static org.assertj.core.api.Assertions.assertThat;

import java.time.Instant;
import org.junit.jupiter.api.DisplayName;
import org.junit.jupiter.api.Test;

class ConsistencyTokenTest {

    @Test
    void roundTrips() {
        ConsistencyToken original = new ConsistencyToken(Instant.ofEpochMilli(1_756_000_000_000L), "shard-7");

        ConsistencyToken decoded = ConsistencyToken.decode(original.encode()).orElseThrow();

        assertThat(decoded.commitTimestamp()).isEqualTo(original.commitTimestamp());
        assertThat(decoded.shardHint()).isEqualTo("shard-7");
    }

    @Test
    @DisplayName("a malformed token is ignored rather than failing the request")
    void malformedTokensDecodeToEmpty() {
        // These come from clients. The worst case of ignoring one is a single
        // slightly stale read; failing the request would be far worse.
        for (String bad : new String[] {"", "   ", "not-base64!!", "YWJj", "!!!!"}) {
            assertThat(ConsistencyToken.decode(bad)).isEmpty();
        }
        assertThat(ConsistencyToken.decode(null)).isEmpty();
    }

    @Test
    void cacheEntryAtOrAfterTheCommitSatisfiesTheToken() {
        Instant commit = Instant.ofEpochMilli(1_000_000);
        ConsistencyToken token = ConsistencyToken.of(commit);

        assertThat(token.isSatisfiedBy(commit)).isTrue();
        assertThat(token.isSatisfiedBy(commit.plusMillis(1))).isTrue();
        assertThat(token.isSatisfiedBy(commit.minusMillis(1))).isFalse();
        assertThat(token.isSatisfiedBy(null)).isFalse();
    }
}
