package app.videoplatform.identity.service;

import app.videoplatform.identity.config.TokenProperties;
import app.videoplatform.identity.domain.RefreshToken;
import app.videoplatform.identity.domain.Role;
import app.videoplatform.identity.domain.Scope;
import app.videoplatform.identity.domain.User;
import app.videoplatform.identity.repo.RefreshTokenRepository;
import io.jsonwebtoken.Claims;
import io.jsonwebtoken.JwtException;
import io.jsonwebtoken.Jwts;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.security.PrivateKey;
import java.security.PublicKey;
import java.security.SecureRandom;
import java.time.Duration;
import java.time.Instant;
import java.util.Base64;
import java.util.Date;
import java.util.HexFormat;
import java.util.Optional;
import java.util.UUID;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

/**
 * Issues and verifies the two-token pair.
 *
 * <p><b>Access token</b> — a short-lived RS256 JWT. The gateway verifies it
 * locally against a cached JWKS, so the common case costs no network hop. The
 * price of that is that a JWT cannot be recalled before it expires, which is
 * why the lifetime is 15 minutes and why {@link User#getTokensValidFrom()}
 * exists as a revocation watermark.
 *
 * <p><b>Refresh token</b> — an opaque random string, stored only as a SHA-256
 * hash, rotated on every use, with family-wide revocation on reuse.
 */
@Service
public class TokenService {

    private static final Logger log = LoggerFactory.getLogger(TokenService.class);
    private static final SecureRandom RANDOM = new SecureRandom();
    private static final int REFRESH_TOKEN_BYTES = 32;

    private final RefreshTokenRepository refreshTokens;
    private final TokenProperties properties;
    private final PrivateKey signingKey;
    private final PublicKey verificationKey;
    private final String keyId;

    public TokenService(RefreshTokenRepository refreshTokens,
                        TokenProperties properties,
                        KeyProvider keyProvider) {
        this.refreshTokens = refreshTokens;
        this.properties = properties;
        this.signingKey = keyProvider.privateKey();
        this.verificationKey = keyProvider.publicKey();
        this.keyId = keyProvider.keyId();
    }

    /** The pair handed to a client after login, registration, or refresh. */
    public record TokenPair(String accessToken, String refreshToken,
                            Instant accessExpiresAt, Instant refreshExpiresAt) {
    }

    /** Everything the gateway needs from a verified access token. */
    public record VerifiedToken(UUID userId, Role role, java.util.Set<Scope> scopes,
                                String jti, Instant issuedAt, Instant expiresAt) {
    }

    /**
     * Millisecond-precision issue time, carried as a private claim.
     *
     * <p>The standard {@code iat} claim is a NumericDate: one-second resolution,
     * rounded down. That is too coarse for the revocation watermark, which is
     * an {@link Instant}. A token minted 200 ms after a revocation reports an
     * {@code iat} at the start of that second — <em>before</em> the watermark —
     * and would be treated as revoked the moment it was issued. In practice
     * that means anyone signing in within the same second as a revocation (or
     * as their own account creation) is rejected with a valid token.
     *
     * <p>Rounding the watermark instead would trade that for a one-second
     * window in which an explicitly revoked token still works. Carrying the
     * precise time costs a few bytes and has neither problem.
     */
    private static final String CLAIM_ISSUED_AT_MS = "iat_ms";

    public String issueAccessToken(User user) {
        Instant now = Instant.now();
        Instant expiry = now.plus(properties.accessTokenTtl());

        return Jwts.builder()
                .header().keyId(keyId).and()
                .subject(user.getUserId().toString())
                .issuer(properties.issuer())
                .audience().add(properties.audience()).and()
                .id(UUID.randomUUID().toString())
                .issuedAt(Date.from(now))
                .expiration(Date.from(expiry))
                .claim("role", user.getRole().toDatabase())
                .claim("scope", Scope.join(user.getRole().scopes()))
                .claim("handle", user.getHandle())
                .claim(CLAIM_ISSUED_AT_MS, now.toEpochMilli())
                .signWith(signingKey, Jwts.SIG.RS256)
                .compact();
    }

    /**
     * Verifies signature, expiry, issuer and audience.
     *
     * <p>The revocation watermark is checked by the caller, which has the user
     * row; doing it here would force a database read into the hot verification
     * path and undo the point of using a JWT.
     */
    public Optional<VerifiedToken> verifyAccessToken(String token) {
        try {
            Claims claims = Jwts.parser()
                    .verifyWith(verificationKey)
                    .requireIssuer(properties.issuer())
                    .requireAudience(properties.audience())
                    // Bounded clock skew: without it, a pod whose clock is a
                    // second fast rejects tokens another pod just issued.
                    .clockSkewSeconds(30)
                    .build()
                    .parseSignedClaims(token)
                    .getPayload();

            return Optional.of(new VerifiedToken(
                    UUID.fromString(claims.getSubject()),
                    Role.fromDatabase(claims.get("role", String.class)),
                    Scope.parse(claims.get("scope", String.class)),
                    claims.getId(),
                    issuedAtOf(claims),
                    claims.getExpiration().toInstant()));
        } catch (JwtException | IllegalArgumentException e) {
            // Never distinguish "expired" from "bad signature" to the caller:
            // the difference is an oracle, and neither is actionable anyway.
            log.debug("access token rejected: {}", e.getMessage());
            return Optional.empty();
        }
    }

    /**
     * Reads the precise issue time, falling back to the coarse {@code iat}.
     *
     * <p>The fallback matters during a rollout: tokens minted by the previous
     * version have no {@code iat_ms}, and rejecting them would sign every
     * active user out the moment this deploys.
     */
    private static Instant issuedAtOf(Claims claims) {
        Long millis = claims.get(CLAIM_ISSUED_AT_MS, Long.class);
        if (millis != null) {
            return Instant.ofEpochMilli(millis);
        }
        return claims.getIssuedAt().toInstant();
    }

    /** True when the token was issued before the user's last force-logout. */
    public boolean isRevoked(VerifiedToken token, User user) {
        Instant validFrom = user.getTokensValidFrom();
        // Strictly before: a token issued at the same instant as the watermark
        // was issued by the revocation itself, and must survive it.
        return validFrom != null && token.issuedAt().isBefore(validFrom);
    }

    /** Starts a new rotation family. Called on login and registration. */
    @Transactional
    public TokenPair issuePair(User user, String userAgent, String ipPrefix) {
        return issuePair(user, UUID.randomUUID(), userAgent, ipPrefix);
    }

    private TokenPair issuePair(User user, UUID familyId, String userAgent, String ipPrefix) {
        String rawRefresh = generateRefreshToken();
        Instant refreshExpiry = Instant.now().plus(properties.refreshTokenTtl());

        refreshTokens.save(RefreshToken.issue(
                user.getUserId(), familyId, hash(rawRefresh), refreshExpiry, userAgent, ipPrefix));

        String access = issueAccessToken(user);
        return new TokenPair(access, encodeRefresh(familyId, rawRefresh),
                Instant.now().plus(properties.accessTokenTtl()), refreshExpiry);
    }

    /** Raised when a refresh token is missing, expired, revoked, or replayed. */
    public static class InvalidRefreshTokenException extends RuntimeException {
        @java.io.Serial
        private static final long serialVersionUID = 1L;

        public InvalidRefreshTokenException(String message) {
            super(message);
        }
    }

    /**
     * Redeems a refresh token, rotating it.
     *
     * <p>The reuse branch is the important one. A token that has already been
     * rotated should never be presented again; when it is, we cannot tell the
     * attacker from the victim, so the entire family is revoked and both are
     * forced to re-authenticate. Letting the request through would leave a
     * thief with indefinite access.
     */
    @Transactional
    public TokenPair rotate(String presentedToken, User user, String userAgent, String ipPrefix) {
        String raw = decodeRefresh(presentedToken);
        RefreshToken stored = refreshTokens.findByTokenHash(hash(raw))
                .orElseThrow(() -> new InvalidRefreshTokenException("unknown refresh token"));

        if (!stored.getUserId().equals(user.getUserId())) {
            // A token that belongs to someone else is either a bug or an
            // attack; revoking is the safe reading of both.
            refreshTokens.revokeFamily(stored.getFamilyId(), Instant.now());
            throw new InvalidRefreshTokenException("refresh token does not belong to this user");
        }

        if (stored.isReplay()) {
            log.warn("refresh token reuse detected, revoking family {} for user {}",
                    stored.getFamilyId(), stored.getUserId());
            refreshTokens.revokeFamily(stored.getFamilyId(), Instant.now());
            throw new InvalidRefreshTokenException("refresh token was already used");
        }

        if (!stored.isUsable(Instant.now())) {
            throw new InvalidRefreshTokenException("refresh token is expired or revoked");
        }

        stored.markUsed();
        refreshTokens.save(stored);

        // Same family: the lineage is what makes reuse detectable.
        return issuePair(user, stored.getFamilyId(), userAgent, ipPrefix);
    }

    /**
     * Resolves the owner of a presented refresh token by looking it up.
     *
     * <p>Callers need the user row before {@link #rotate} can validate, and the
     * family prefix embedded in the token must not be trusted for that — a
     * forged prefix would otherwise select someone else's account. Resolving
     * through the hash means only a token we actually issued resolves at all.
     */
    @Transactional(readOnly = true)
    public Optional<UUID> ownerOf(String presentedToken) {
        if (presentedToken == null || presentedToken.isBlank()) {
            return Optional.empty();
        }
        return refreshTokens.findByTokenHash(hash(decodeRefresh(presentedToken)))
                .map(RefreshToken::getUserId);
    }

    /** Ends one session. */
    @Transactional
    public void revokeFamilyOf(String presentedToken) {
        String raw = decodeRefresh(presentedToken);
        refreshTokens.findByTokenHash(hash(raw)).ifPresent(
                t -> refreshTokens.revokeFamily(t.getFamilyId(), Instant.now()));
    }

    /** Ends every session. Pair with {@link User#revokeAllTokens()}. */
    @Transactional
    public int revokeAllSessions(UUID userId) {
        return refreshTokens.revokeAllForUser(userId, Instant.now());
    }

    @Transactional
    public int purgeExpired(Duration olderThan) {
        return refreshTokens.deleteExpiredBefore(Instant.now().minus(olderThan));
    }

    private static String generateRefreshToken() {
        byte[] bytes = new byte[REFRESH_TOKEN_BYTES];
        RANDOM.nextBytes(bytes);
        return Base64.getUrlEncoder().withoutPadding().encodeToString(bytes);
    }

    /**
     * Prefixing the family ID makes a token self-describing for logging and
     * debugging without a database read. It is not a secret — the random half
     * is what provides the entropy.
     */
    private static String encodeRefresh(UUID familyId, String raw) {
        return familyId + "." + raw;
    }

    private static String decodeRefresh(String presented) {
        if (presented == null || presented.isBlank()) {
            throw new InvalidRefreshTokenException("refresh token is required");
        }
        int dot = presented.indexOf('.');
        return dot < 0 ? presented : presented.substring(dot + 1);
    }

    static String hash(String raw) {
        try {
            MessageDigest digest = MessageDigest.getInstance("SHA-256");
            return HexFormat.of().formatHex(digest.digest(raw.getBytes(StandardCharsets.UTF_8)));
        } catch (NoSuchAlgorithmException e) {
            throw new IllegalStateException("SHA-256 is required by the JVM spec", e);
        }
    }
}
