# Shared build for the JVM services.
#   docker build -f services/jvm/Dockerfile --build-arg SERVICE=identity-service .

# ---- build ----
FROM eclipse-temurin:21-jdk-jammy AS build

ARG SERVICE
WORKDIR /src

# Manifests first so the dependency layer caches independently of source edits.
COPY services/jvm/gradlew services/jvm/settings.gradle.kts services/jvm/build.gradle.kts ./
COPY services/jvm/gradle ./gradle
COPY services/jvm/common/build.gradle.kts ./common/
COPY services/jvm/${SERVICE}/build.gradle.kts ./${SERVICE}/
RUN chmod +x gradlew && ./gradlew --no-daemon :${SERVICE}:dependencies --quiet || true

COPY services/jvm/common ./common
COPY services/jvm/${SERVICE} ./${SERVICE}
RUN ./gradlew --no-daemon :${SERVICE}:bootJar -x test

# Exploding the jar means the dependency classes land in their own image layer,
# so a code change ships a few hundred kilobytes instead of the whole fat jar.
RUN mkdir -p /extracted && cd /extracted && \
    java -Djarmode=tools -jar /src/${SERVICE}/build/libs/${SERVICE}.jar extract --layers --launcher

# ---- runtime ----
FROM eclipse-temurin:21-jre-jammy

ARG SERVICE
ENV SERVICE=${SERVICE}

RUN groupadd --system --gid 65532 videoplatform && \
    useradd --system --uid 65532 --gid videoplatform --no-create-home videoplatform

WORKDIR /app
COPY --from=build /extracted/${SERVICE}/dependencies/ ./
COPY --from=build /extracted/${SERVICE}/spring-boot-loader/ ./
COPY --from=build /extracted/${SERVICE}/snapshot-dependencies/ ./
COPY --from=build /extracted/${SERVICE}/application/ ./

USER 65532:65532
EXPOSE 8080 9090

# MaxRAMPercentage rather than a fixed -Xmx: the JVM then respects whatever the
# container limit is, so changing the Kubernetes memory limit does not require
# a matching change here.
ENV JAVA_OPTS="-XX:MaxRAMPercentage=75 -XX:+UseG1GC -XX:+ExitOnOutOfMemoryError -Djava.security.egd=file:/dev/./urandom"

ENTRYPOINT ["sh", "-c", "exec java $JAVA_OPTS org.springframework.boot.loader.launch.JarLauncher"]
