package app.videoplatform.identity.domain;

import java.util.Arrays;
import java.util.Collections;
import java.util.LinkedHashSet;
import java.util.Set;

/**
 * Roles grant scopes; scopes gate endpoints.
 *
 * <p>The claim set stays small on purpose — a token carries roles and scopes,
 * never a list of owned resources, which would be unbounded and would go stale
 * the moment the user uploaded something. Resource-level checks happen in the
 * service that owns the resource.
 */
public enum Role {
    VIEWER(Scope.VIDEO_READ, Scope.COMMENT_WRITE),

    CREATOR(Scope.VIDEO_READ, Scope.COMMENT_WRITE, Scope.VIDEO_WRITE,
            Scope.VIDEO_DELETE, Scope.CHANNEL_MANAGE, Scope.ANALYTICS_READ),

    MODERATOR(Scope.VIDEO_READ, Scope.COMMENT_WRITE, Scope.VIDEO_WRITE,
            Scope.VIDEO_DELETE, Scope.CHANNEL_MANAGE, Scope.ANALYTICS_READ,
            Scope.MODERATION_ACT),

    ADMIN(Scope.values());

    private final Set<Scope> scopes;

    Role(Scope... scopes) {
        this.scopes = Collections.unmodifiableSet(new LinkedHashSet<>(Arrays.asList(scopes)));
    }

    public Set<Scope> scopes() {
        return scopes;
    }

    public boolean grants(Scope scope) {
        return scopes.contains(scope);
    }

    /** Parses the persisted lowercase form, defaulting to the least privileged role. */
    public static Role fromDatabase(String value) {
        if (value == null || value.isBlank()) {
            return VIEWER;
        }
        try {
            return Role.valueOf(value.trim().toUpperCase());
        } catch (IllegalArgumentException e) {
            // An unrecognised role must never widen access. Falling back to
            // VIEWER means a bad migration degrades permissions rather than
            // silently granting them.
            return VIEWER;
        }
    }

    public String toDatabase() {
        return name().toLowerCase();
    }
}
