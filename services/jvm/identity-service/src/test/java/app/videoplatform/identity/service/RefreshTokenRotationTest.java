package app.videoplatform.identity.service;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;

import app.videoplatform.identity.domain.User;
import app.videoplatform.identity.repo.RefreshTokenRepository;
import app.videoplatform.identity.repo.UserRepository;
import java.util.UUID;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.DisplayName;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.test.context.ActiveProfiles;
import org.springframework.transaction.annotation.Transactional;

/**
 * Refresh-token rotation and reuse detection.
 *
 * <p>These are the tests that matter most in this service: they are the
 * difference between a stolen refresh token granting a single window of access
 * and granting indefinite access.
 */
@SpringBootTest
@ActiveProfiles("test")
@Transactional
class RefreshTokenRotationTest {

    @Autowired
    private TokenService tokens;

    @Autowired
    private UserRepository users;

    @Autowired
    private RefreshTokenRepository refreshTokens;

    private User user;

    @BeforeEach
    void createUser() {
        user = users.save(User.create(
                "tester" + UUID.randomUUID().toString().substring(0, 8),
                UUID.randomUUID() + "@example.test",
                "Tester",
                "$2a$10$notarealhashnotarealhashnotarealhashnotarealhash"));
    }

    @Test
    @DisplayName("rotating a refresh token issues a new pair and invalidates the old one")
    void rotationIssuesNewPair() {
        TokenService.TokenPair first = tokens.issuePair(user, "test-agent", "10.0.0.0");

        TokenService.TokenPair second = tokens.rotate(first.refreshToken(), user, "test-agent", "10.0.0.0");

        assertThat(second.refreshToken()).isNotEqualTo(first.refreshToken());
        assertThat(second.accessToken()).isNotEqualTo(first.accessToken());

        // The old token is now spent, so presenting it again is a replay.
        assertThatThrownBy(() -> tokens.rotate(first.refreshToken(), user, "test-agent", "10.0.0.0"))
                .isInstanceOf(TokenService.InvalidRefreshTokenException.class);
    }

    @Test
    @DisplayName("rotation keeps the family, so the whole lineage stays traceable")
    void rotationStaysInTheSameFamily() {
        TokenService.TokenPair first = tokens.issuePair(user, null, null);
        UUID familyId = refreshTokens.findByTokenHash(hashOf(first.refreshToken())).orElseThrow().getFamilyId();

        TokenService.TokenPair second = tokens.rotate(first.refreshToken(), user, null, null);
        UUID secondFamily = refreshTokens.findByTokenHash(hashOf(second.refreshToken())).orElseThrow().getFamilyId();

        assertThat(secondFamily).isEqualTo(familyId);
        assertThat(refreshTokens.countByFamilyId(familyId)).isEqualTo(2);
    }

    @Test
    @DisplayName("reusing a spent token revokes the entire family")
    void reuseRevokesTheWholeFamily() {
        // The scenario: an attacker captures token A, the victim rotates it to
        // B, then the attacker presents A. We cannot tell which party is which,
        // so both lose access and must re-authenticate.
        TokenService.TokenPair a = tokens.issuePair(user, null, null);
        TokenService.TokenPair b = tokens.rotate(a.refreshToken(), user, null, null);

        assertThatThrownBy(() -> tokens.rotate(a.refreshToken(), user, null, null))
                .isInstanceOf(TokenService.InvalidRefreshTokenException.class)
                .hasMessageContaining("already used");

        // B must now be dead too — that is the point of family revocation.
        assertThatThrownBy(() -> tokens.rotate(b.refreshToken(), user, null, null))
                .isInstanceOf(TokenService.InvalidRefreshTokenException.class);
    }

    @Test
    @DisplayName("a refresh token belonging to another user is rejected and its family revoked")
    void crossUserTokenIsRejected() {
        User other = users.save(User.create(
                "other" + UUID.randomUUID().toString().substring(0, 8),
                UUID.randomUUID() + "@example.test", "Other", null));

        TokenService.TokenPair theirs = tokens.issuePair(other, null, null);

        assertThatThrownBy(() -> tokens.rotate(theirs.refreshToken(), user, null, null))
                .isInstanceOf(TokenService.InvalidRefreshTokenException.class);

        // And it is revoked, not merely refused — a token presented by the
        // wrong party is either a bug or an attack.
        assertThatThrownBy(() -> tokens.rotate(theirs.refreshToken(), other, null, null))
                .isInstanceOf(TokenService.InvalidRefreshTokenException.class);
    }

    @Test
    @DisplayName("the raw refresh token is never persisted")
    void rawTokenIsNotStored() {
        TokenService.TokenPair pair = tokens.issuePair(user, null, null);

        // A database disclosure must not yield usable credentials.
        assertThat(refreshTokens.findAll())
                .noneMatch(t -> t.getTokenHash().contains(pair.refreshToken()));
        assertThat(refreshTokens.findByTokenHash(pair.refreshToken())).isEmpty();
        assertThat(refreshTokens.findByTokenHash(hashOf(pair.refreshToken()))).isPresent();
    }

    @Test
    @DisplayName("an issued access token verifies and carries the user's role and scopes")
    void accessTokenVerifies() {
        String token = tokens.issueAccessToken(user);

        TokenService.VerifiedToken verified = tokens.verifyAccessToken(token).orElseThrow();

        assertThat(verified.userId()).isEqualTo(user.getUserId());
        assertThat(verified.role()).isEqualTo(user.getRole());
        assertThat(verified.scopes()).isEqualTo(user.getRole().scopes());
    }

    @Test
    @DisplayName("a tampered access token does not verify")
    void tamperedAccessTokenIsRejected() {
        String token = tokens.issueAccessToken(user);

        // Flip a character in the payload segment; the signature must not match.
        String[] parts = token.split("\\.");
        String tampered = parts[0] + "." + parts[1].substring(0, parts[1].length() - 2) + "XY." + parts[2];

        assertThat(tokens.verifyAccessToken(tampered)).isEmpty();
    }

    @Test
    @DisplayName("logout everywhere revokes tokens issued before the watermark")
    void watermarkRevokesEarlierTokens() {
        String token = tokens.issueAccessToken(user);
        TokenService.VerifiedToken verified = tokens.verifyAccessToken(token).orElseThrow();

        assertThat(tokens.isRevoked(verified, user)).isFalse();

        user.revokeAllTokens();
        users.save(user);

        // The token still verifies cryptographically — a JWT cannot be recalled
        // — but the watermark makes it unusable.
        assertThat(tokens.verifyAccessToken(token)).isPresent();
        assertThat(tokens.isRevoked(verified, user)).isTrue();
    }

    @Test
    @DisplayName("logout revokes only the session it was called with")
    void logoutRevokesOneFamilyOnly() {
        TokenService.TokenPair phone = tokens.issuePair(user, "phone", null);
        TokenService.TokenPair laptop = tokens.issuePair(user, "laptop", null);

        tokens.revokeFamilyOf(phone.refreshToken());

        assertThatThrownBy(() -> tokens.rotate(phone.refreshToken(), user, null, null))
                .isInstanceOf(TokenService.InvalidRefreshTokenException.class);
        // Signing out on one device must not sign you out on the others.
        assertThat(tokens.rotate(laptop.refreshToken(), user, null, null)).isNotNull();
    }

    private static String hashOf(String presentedToken) {
        int dot = presentedToken.indexOf('.');
        return TokenService.hash(dot < 0 ? presentedToken : presentedToken.substring(dot + 1));
    }
}
