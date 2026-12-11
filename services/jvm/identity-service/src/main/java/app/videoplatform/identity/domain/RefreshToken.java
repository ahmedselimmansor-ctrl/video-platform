package app.videoplatform.identity.domain;

import jakarta.persistence.Column;
import jakarta.persistence.Entity;
import jakarta.persistence.Id;
import jakarta.persistence.Table;
import java.time.Instant;
import java.util.UUID;

/**
 * One refresh token in a rotation family.
 *
 * <p>Refresh tokens rotate on every use: redeeming one issues a replacement and
 * marks this row used. Presenting an already-used token means the token was
 * captured — either the attacker is replaying it or the legitimate client is,
 * having already been overtaken. There is no way to tell which, so the whole
 * family is revoked. That is the standard OAuth 2.1 reuse-detection rule, and
 * it turns a stolen refresh token from indefinite access into a single window
 * that ends the moment either party uses it twice.
 */
@Entity
@Table(name = "refresh_tokens")
public class RefreshToken {

    @Id
    @Column(name = "token_id", nullable = false, updatable = false)
    private UUID tokenId;

    @Column(name = "user_id", nullable = false)
    private UUID userId;

    /** All descendants of one login share this, so a reuse revokes the lineage. */
    @Column(name = "family_id", nullable = false)
    private UUID familyId;

    /**
     * SHA-256 of the raw token. The raw value is returned to the client once and
     * never stored, so a database disclosure does not yield usable tokens.
     */
    @Column(name = "token_hash", nullable = false, length = 64)
    private String tokenHash;

    /** Non-null means already rotated. A second presentation is theft. */
    @Column(name = "used_at")
    private Instant usedAt;

    @Column(name = "revoked_at")
    private Instant revokedAt;

    @Column(name = "expires_at", nullable = false)
    private Instant expiresAt;

    @Column(name = "user_agent", length = 500)
    private String userAgent;

    /** Truncated to a prefix; a full client IP is more PII than we need. */
    @Column(name = "ip_prefix", length = 45)
    private String ipPrefix;

    @Column(name = "created_at", nullable = false, updatable = false)
    private Instant createdAt;

    protected RefreshToken() {
        // JPA
    }

    public static RefreshToken issue(UUID userId, UUID familyId, String tokenHash,
                                     Instant expiresAt, String userAgent, String ipPrefix) {
        RefreshToken t = new RefreshToken();
        t.tokenId = UUID.randomUUID();
        t.userId = userId;
        t.familyId = familyId;
        t.tokenHash = tokenHash;
        t.expiresAt = expiresAt;
        t.userAgent = truncate(userAgent, 500);
        t.ipPrefix = ipPrefix;
        t.createdAt = Instant.now();
        return t;
    }

    public boolean isUsable(Instant now) {
        return usedAt == null && revokedAt == null && now.isBefore(expiresAt);
    }

    public boolean isReplay() {
        return usedAt != null;
    }

    public void markUsed() {
        this.usedAt = Instant.now();
    }

    public void revoke() {
        if (this.revokedAt == null) {
            this.revokedAt = Instant.now();
        }
    }

    private static String truncate(String s, int max) {
        if (s == null) {
            return null;
        }
        return s.length() <= max ? s : s.substring(0, max);
    }

    public UUID getTokenId() {
        return tokenId;
    }

    public UUID getUserId() {
        return userId;
    }

    public UUID getFamilyId() {
        return familyId;
    }

    public String getTokenHash() {
        return tokenHash;
    }

    public Instant getUsedAt() {
        return usedAt;
    }

    public Instant getRevokedAt() {
        return revokedAt;
    }

    public Instant getExpiresAt() {
        return expiresAt;
    }
}
