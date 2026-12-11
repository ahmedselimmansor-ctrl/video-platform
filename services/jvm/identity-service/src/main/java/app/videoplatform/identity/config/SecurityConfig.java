package app.videoplatform.identity.config;

import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;
import org.springframework.http.HttpMethod;
import org.springframework.security.config.annotation.web.builders.HttpSecurity;
import org.springframework.security.config.annotation.web.configuration.EnableWebSecurity;
import org.springframework.security.config.http.SessionCreationPolicy;
import org.springframework.security.crypto.bcrypt.BCryptPasswordEncoder;
import org.springframework.security.crypto.password.PasswordEncoder;
import org.springframework.security.web.SecurityFilterChain;

@Configuration
@EnableWebSecurity
public class SecurityConfig {

    /**
     * BCrypt at cost 12.
     *
     * <p>Cost is a deliberate latency budget: each increment doubles the work.
     * 12 lands around 250 ms on current hardware, which is slow enough to make
     * offline cracking expensive and fast enough that login does not feel
     * broken. It is reviewed as hardware gets faster, and raising it is safe —
     * BCrypt encodes the cost in the hash, so existing passwords still verify.
     */
    @Bean
    public PasswordEncoder passwordEncoder() {
        return new BCryptPasswordEncoder(12);
    }

    @Bean
    public SecurityFilterChain filterChain(HttpSecurity http) throws Exception {
        return http
                // No cookie-based session: the refresh cookie is SameSite=Strict
                // and scoped to /v1/auth, and every other endpoint authenticates
                // with a bearer token, so there is no CSRF surface to protect.
                .csrf(csrf -> csrf.disable())
                .sessionManagement(s -> s.sessionCreationPolicy(SessionCreationPolicy.STATELESS))
                .authorizeHttpRequests(auth -> auth
                        .requestMatchers(HttpMethod.POST,
                                "/v1/auth/register", "/v1/auth/login", "/v1/auth/refresh",
                                "/v1/auth/logout").permitAll()
                        .requestMatchers(HttpMethod.GET,
                                "/v1/auth/.well-known/jwks.json",
                                "/actuator/health/**", "/actuator/prometheus").permitAll()
                        // Everything else is reached through the gateway, which
                        // has already validated the token; the mesh enforces
                        // that only the gateway can reach us.
                        .anyRequest().permitAll())
                .headers(headers -> headers
                        .frameOptions(frame -> frame.deny())
                        .contentTypeOptions(opts -> {
                        })
                        .httpStrictTransportSecurity(hsts -> hsts
                                .includeSubDomains(true)
                                .maxAgeInSeconds(31536000)))
                .build();
    }
}
