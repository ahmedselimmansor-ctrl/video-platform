package app.videoplatform.identity.domain;

import jakarta.persistence.Column;
import jakarta.persistence.Entity;
import jakarta.persistence.Id;
import jakarta.persistence.Table;
import java.time.Instant;
import java.util.UUID;

@Entity
@Table(name = "users")
public class User {

    @Id
    @Column(name = "user_id", nullable = false, updatable = false)
    private UUID userId;

    @Column(nullable = false, unique = true, length = 30)
    private String handle;

    @Column(nullable = false, unique = true, length = 320)
    private String email;

    @Column(name = "email_verified", nullable = false)
    private boolean emailVerified;

    /**
     * BCrypt hash. Null for accounts created through an OAuth provider, which
     * have no password to verify.
     */
    @Column(name = "password_hash")
    private String passwordHash;

    @Column(name = "display_name", nullable = false, length = 100)
    private String displayName;

    @Column(name = "avatar_url")
    private String avatarUrl;

    @Column(name = "banner_url")
    private String bannerUrl;

    @Column(length = 1000)
    private String bio;

    @Column(length = 2)
    private String country;

    @Column(nullable = false, length = 20)
    private String role = Role.VIEWER.toDatabase();

    @Column(nullable = false, length = 20)
    private String status = "active";

    @Column(name = "subscriber_count", nullable = false)
    private long subscriberCount;

    @Column(nullable = false)
    private boolean verified;

    /**
     * Every access token issued before this instant is treated as revoked.
     *
     * <p>A JWT cannot be recalled once issued, so "log out everywhere" is
     * implemented as a watermark rather than a blocklist of individual tokens:
     * one column, one comparison, no unbounded set to maintain.
     */
    @Column(name = "tokens_valid_from")
    private Instant tokensValidFrom;

    @Column(name = "created_at", nullable = false, updatable = false)
    private Instant createdAt;

    @Column(name = "updated_at", nullable = false)
    private Instant updatedAt;

    protected User() {
        // JPA
    }

    public static User create(String handle, String email, String displayName, String passwordHash) {
        User u = new User();
        Instant now = Instant.now();
        u.userId = UUID.randomUUID();
        u.handle = handle;
        u.email = email;
        u.displayName = displayName;
        u.passwordHash = passwordHash;
        u.createdAt = now;
        u.updatedAt = now;
        u.tokensValidFrom = now;
        return u;
    }

    public boolean isActive() {
        return "active".equals(status);
    }

    /** Invalidates every access token issued so far. */
    public void revokeAllTokens() {
        this.tokensValidFrom = Instant.now();
        this.updatedAt = this.tokensValidFrom;
    }

    public void promoteToCreator() {
        if (Role.fromDatabase(role) == Role.VIEWER) {
            this.role = Role.CREATOR.toDatabase();
            this.updatedAt = Instant.now();
        }
    }

    public UUID getUserId() {
        return userId;
    }

    public String getHandle() {
        return handle;
    }

    public String getEmail() {
        return email;
    }

    public boolean isEmailVerified() {
        return emailVerified;
    }

    public String getPasswordHash() {
        return passwordHash;
    }

    public String getDisplayName() {
        return displayName;
    }

    public String getAvatarUrl() {
        return avatarUrl;
    }

    public String getBannerUrl() {
        return bannerUrl;
    }

    public String getBio() {
        return bio;
    }

    public String getCountry() {
        return country;
    }

    public Role getRole() {
        return Role.fromDatabase(role);
    }

    public String getStatus() {
        return status;
    }

    public long getSubscriberCount() {
        return subscriberCount;
    }

    public boolean isVerified() {
        return verified;
    }

    public Instant getTokensValidFrom() {
        return tokensValidFrom;
    }

    public Instant getCreatedAt() {
        return createdAt;
    }
}
