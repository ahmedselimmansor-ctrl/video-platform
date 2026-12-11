package app.videoplatform.identity.config;

import jakarta.validation.constraints.NotBlank;
import java.time.Duration;
import org.springframework.boot.context.properties.ConfigurationProperties;
import org.springframework.validation.annotation.Validated;

/**
 * Token lifetimes and identity.
 *
 * <p>The access-token TTL is the lever that trades verification cost against
 * revocation latency: shorter means a compromised token dies sooner, but every
 * client refreshes more often. Fifteen minutes keeps refresh traffic negligible
 * while bounding the damage from a leaked token.
 */
@Validated
@ConfigurationProperties(prefix = "videoplatform.token")
public record TokenProperties(
        @NotBlank String issuer,
        @NotBlank String audience,
        Duration accessTokenTtl,
        Duration refreshTokenTtl,
        /** PEM-encoded RSA private key, injected from Secret Manager. */
        String privateKeyPem,
        String publicKeyPem,
        String keyId) {

    public TokenProperties {
        if (accessTokenTtl == null) {
            accessTokenTtl = Duration.ofMinutes(15);
        }
        if (refreshTokenTtl == null) {
            refreshTokenTtl = Duration.ofDays(30);
        }
        if (keyId == null || keyId.isBlank()) {
            keyId = "video-platform-signing-key";
        }
    }
}
