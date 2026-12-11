package app.videoplatform.identity.web;

import app.videoplatform.identity.service.AuthService;
import app.videoplatform.identity.service.TokenService;
import jakarta.servlet.http.HttpServletRequest;
import java.net.URI;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.http.HttpStatus;
import org.springframework.http.ProblemDetail;
import org.springframework.web.bind.MethodArgumentNotValidException;
import org.springframework.web.bind.annotation.ExceptionHandler;
import org.springframework.web.bind.annotation.RestControllerAdvice;

/**
 * Maps exceptions to RFC 9457 problem+json, matching the shape every other
 * service in the platform returns (see docs/04-api-contracts.md).
 */
@RestControllerAdvice
public class ProblemExceptionHandler {

    private static final Logger log = LoggerFactory.getLogger(ProblemExceptionHandler.class);
    private static final String TYPE_BASE = "https://api.video-platform.app/errors/";

    @ExceptionHandler(AuthService.RegistrationException.class)
    public ProblemDetail onRegistration(AuthService.RegistrationException e, HttpServletRequest request) {
        ProblemDetail problem = base(HttpStatus.UNPROCESSABLE_ENTITY, "validation-failed",
                "Validation failed", e.getMessage(), request);
        problem.setProperty("errors", java.util.Map.of(e.field(), e.getMessage()));
        return problem;
    }

    @ExceptionHandler(AuthService.AuthenticationFailedException.class)
    public ProblemDetail onAuthFailure(AuthService.AuthenticationFailedException e, HttpServletRequest request) {
        // The detail is deliberately vague. Distinguishing "no such user" from
        // "wrong password" turns the login form into an account-enumeration
        // oracle.
        return base(HttpStatus.UNAUTHORIZED, "invalid-credentials",
                "Authentication failed", "The credentials provided are not valid.", request);
    }

    @ExceptionHandler(TokenService.InvalidRefreshTokenException.class)
    public ProblemDetail onInvalidRefresh(TokenService.InvalidRefreshTokenException e, HttpServletRequest request) {
        log.info("refresh rejected: {}", e.getMessage());
        return base(HttpStatus.UNAUTHORIZED, "invalid-refresh-token",
                "Session expired",
                "Your session has ended. Please sign in again.", request);
    }

    @ExceptionHandler(MethodArgumentNotValidException.class)
    public ProblemDetail onValidation(MethodArgumentNotValidException e, HttpServletRequest request) {
        ProblemDetail problem = base(HttpStatus.UNPROCESSABLE_ENTITY, "validation-failed",
                "Validation failed", "One or more fields are invalid.", request);

        java.util.Map<String, String> fields = new java.util.LinkedHashMap<>();
        e.getBindingResult().getFieldErrors()
                .forEach(error -> fields.putIfAbsent(error.getField(), error.getDefaultMessage()));
        problem.setProperty("errors", fields);
        return problem;
    }

    @ExceptionHandler(Exception.class)
    public ProblemDetail onUnexpected(Exception e, HttpServletRequest request) {
        // Log the cause, return nothing about it: an unexpected exception must
        // never serialise internals to a client.
        log.error("unhandled exception on {} {}", request.getMethod(), request.getRequestURI(), e);
        return base(HttpStatus.INTERNAL_SERVER_ERROR, "internal",
                "Internal server error", "Something went wrong on our side.", request);
    }

    private static ProblemDetail base(HttpStatus status, String reason, String title,
                                      String detail, HttpServletRequest request) {
        ProblemDetail problem = ProblemDetail.forStatusAndDetail(status, detail);
        problem.setType(URI.create(TYPE_BASE + reason));
        problem.setTitle(title);
        problem.setInstance(URI.create(request.getRequestURI()));

        String requestId = request.getHeader("X-Request-Id");
        if (requestId != null) {
            problem.setProperty("trace_id", requestId);
        }
        return problem;
    }
}
