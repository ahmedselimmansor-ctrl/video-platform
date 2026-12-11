package app.videoplatform.identity.web;

import app.videoplatform.identity.domain.Scope;
import app.videoplatform.identity.domain.User;
import app.videoplatform.identity.service.AuthService;
import app.videoplatform.identity.service.KeyProvider;
import app.videoplatform.identity.service.TokenService;
import jakarta.servlet.http.HttpServletRequest;
import jakarta.validation.Valid;
import jakarta.validation.constraints.NotBlank;
import jakarta.validation.constraints.Size;
import java.time.Duration;
import java.time.Instant;
import java.util.Map;
import java.util.UUID;
import org.springframework.http.HttpHeaders;
import org.springframework.http.HttpStatus;
import org.springframework.http.ResponseCookie;
import org.springframework.http.ResponseEntity;
import org.springframework.web.bind.annotation.CookieValue;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RequestBody;
import org.springframework.web.bind.annotation.RequestHeader;
import org.springframework.web.bind.annotation.RequestMapping;
import org.springframework.web.bind.annotation.RestController;

@RestController
@RequestMapping("/v1/auth")
public class AuthController {

    private static final String REFRESH_COOKIE = "video_platform_rt";

    private final AuthService auth;
    private final TokenService tokens;
    private final KeyProvider keys;
    private final boolean secureCookies;

    public AuthController(AuthService auth, TokenService tokens, KeyProvider keys,
                          org.springframework.core.env.Environment environment) {
        this.auth = auth;
        this.tokens = tokens;
        this.keys = keys;
        // Secure cookies are not sendable over plain http://localhost, so the
        // flag follows the environment rather than being hardcoded either way.
        this.secureCookies = !environment.matchesProfiles("dev", "test");
    }

    public record RegisterRequest(
            @NotBlank @Size(min = 3, max = 30) String handle,
            @NotBlank @Size(max = 320) String email,
            @Size(max = 100) String displayName,
            @NotBlank @Size(min = 12, max = 200) String password) {
    }

    public record LoginRequest(
            @NotBlank String identifier,
            @NotBlank String password) {
    }

    public record TokenResponse(String accessToken, String tokenType, long expiresIn, UserResponse user) {
    }

    public record UserResponse(String userId, String handle, String displayName, String avatarUrl,
                               String role, String scopes, boolean verified, long subscriberCount) {
        static UserResponse from(User u) {
            return new UserResponse(
                    u.getUserId().toString(), u.getHandle(), u.getDisplayName(), u.getAvatarUrl(),
                    u.getRole().toDatabase(), Scope.join(u.getRole().scopes()),
                    u.isVerified(), u.getSubscriberCount());
        }
    }

    @PostMapping("/register")
    public ResponseEntity<TokenResponse> register(@Valid @RequestBody RegisterRequest body,
                                                  HttpServletRequest request) {
        AuthService.Session session = auth.register(
                body.handle(), body.email(), body.displayName(), body.password(),
                request.getHeader(HttpHeaders.USER_AGENT), ipPrefix(request));
        return respond(session, HttpStatus.CREATED);
    }

    @PostMapping("/login")
    public ResponseEntity<TokenResponse> login(@Valid @RequestBody LoginRequest body,
                                               HttpServletRequest request) {
        AuthService.Session session = auth.login(
                body.identifier(), body.password(),
                request.getHeader(HttpHeaders.USER_AGENT), ipPrefix(request));
        return respond(session, HttpStatus.OK);
    }

    /**
     * Rotates the refresh token.
     *
     * <p>The refresh token travels in an httpOnly cookie, never in the response
     * body: JavaScript cannot read it, so an XSS bug cannot exfiltrate a
     * long-lived credential. The access token does go in the body, because it
     * is short-lived and the client needs to attach it to requests.
     */
    @PostMapping("/refresh")
    public ResponseEntity<TokenResponse> refresh(
            @CookieValue(name = REFRESH_COOKIE, required = false) String cookieToken,
            @RequestHeader(name = "X-Refresh-Token", required = false) String headerToken,
            HttpServletRequest request) {

        // The header form exists for native clients, which have no cookie jar.
        String presented = cookieToken != null ? cookieToken : headerToken;
        AuthService.Session session = auth.refresh(
                presented, request.getHeader(HttpHeaders.USER_AGENT), ipPrefix(request));
        return respond(session, HttpStatus.OK);
    }

    @PostMapping("/logout")
    public ResponseEntity<Void> logout(
            @CookieValue(name = REFRESH_COOKIE, required = false) String cookieToken,
            @RequestHeader(name = "X-Refresh-Token", required = false) String headerToken) {

        String presented = cookieToken != null ? cookieToken : headerToken;
        if (presented != null) {
            auth.logout(presented);
        }
        return ResponseEntity.noContent()
                .header(HttpHeaders.SET_COOKIE, expiredRefreshCookie().toString())
                .build();
    }

    @PostMapping("/logout-everywhere")
    public ResponseEntity<Void> logoutEverywhere(@RequestHeader("X-User-Id") String userId) {
        auth.logoutEverywhere(UUID.fromString(userId));
        return ResponseEntity.noContent()
                .header(HttpHeaders.SET_COOKIE, expiredRefreshCookie().toString())
                .build();
    }

    /**
     * Public key set. The gateway fetches and caches this so it can verify
     * access tokens locally — that is what keeps auth off the network path for
     * the common request.
     */
    @GetMapping("/.well-known/jwks.json")
    public Map<String, Object> jwks() {
        return keys.asJwks();
    }

    private ResponseEntity<TokenResponse> respond(AuthService.Session session, HttpStatus status) {
        TokenService.TokenPair pair = session.tokens();
        long expiresIn = Duration.between(Instant.now(), pair.accessExpiresAt()).toSeconds();

        return ResponseEntity.status(status)
                .header(HttpHeaders.SET_COOKIE, refreshCookie(pair).toString())
                .body(new TokenResponse(
                        pair.accessToken(), "Bearer", Math.max(expiresIn, 0),
                        UserResponse.from(session.user())));
    }

    private ResponseCookie refreshCookie(TokenService.TokenPair pair) {
        return ResponseCookie.from(REFRESH_COOKIE, pair.refreshToken())
                .httpOnly(true)
                .secure(secureCookies)
                // Strict rather than Lax: the refresh endpoint is never a
                // legitimate cross-site navigation target, so there is nothing
                // to lose and one CSRF vector to close.
                .sameSite("Strict")
                .path("/v1/auth")
                .maxAge(Duration.between(Instant.now(), pair.refreshExpiresAt()))
                .build();
    }

    private ResponseCookie expiredRefreshCookie() {
        return ResponseCookie.from(REFRESH_COOKIE, "")
                .httpOnly(true).secure(secureCookies).sameSite("Strict")
                .path("/v1/auth").maxAge(Duration.ZERO).build();
    }

    /**
     * Truncates the client address to a /24 (or /48 for IPv6). Enough to spot
     * a session moving between networks, without storing a full address.
     */
    private static String ipPrefix(HttpServletRequest request) {
        String forwarded = request.getHeader("X-Forwarded-For");
        String address = forwarded != null && !forwarded.isBlank()
                ? forwarded.split(",")[0].trim()
                : request.getRemoteAddr();
        if (address == null) {
            return null;
        }
        if (address.contains(":")) {
            String[] groups = address.split(":");
            return String.join(":", java.util.Arrays.copyOf(groups, Math.min(3, groups.length))) + "::";
        }
        int lastDot = address.lastIndexOf('.');
        return lastDot > 0 ? address.substring(0, lastDot) + ".0" : address;
    }
}
