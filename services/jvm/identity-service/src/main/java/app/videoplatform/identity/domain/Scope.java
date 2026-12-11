package app.videoplatform.identity.domain;

import java.util.Arrays;
import java.util.LinkedHashSet;
import java.util.Set;
import java.util.stream.Collectors;

/** Fine-grained permissions carried in the {@code scope} claim. */
public enum Scope {
    VIDEO_READ("video:read"),
    VIDEO_WRITE("video:write"),
    VIDEO_DELETE("video:delete"),
    COMMENT_WRITE("comment:write"),
    CHANNEL_MANAGE("channel:manage"),
    MODERATION_ACT("moderation:act"),
    ANALYTICS_READ("analytics:read"),
    ADMIN_ALL("admin:*");

    private final String value;

    Scope(String value) {
        this.value = value;
    }

    public String value() {
        return value;
    }

    public static String join(Set<Scope> scopes) {
        return scopes.stream().map(Scope::value).collect(Collectors.joining(" "));
    }

    /** Parses a space-delimited scope claim, ignoring anything unrecognised. */
    public static Set<Scope> parse(String claim) {
        if (claim == null || claim.isBlank()) {
            return Set.of();
        }
        return Arrays.stream(claim.trim().split("\\s+"))
                .map(Scope::fromValue)
                .filter(java.util.Objects::nonNull)
                .collect(Collectors.toCollection(LinkedHashSet::new));
    }

    private static Scope fromValue(String value) {
        for (Scope s : values()) {
            if (s.value.equals(value)) {
                return s;
            }
        }
        // Unknown scopes are dropped rather than rejected, so a token issued by
        // a newer version does not break an older verifier.
        return null;
    }
}
