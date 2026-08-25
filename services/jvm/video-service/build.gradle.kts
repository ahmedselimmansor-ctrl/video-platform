plugins {
    alias(libs.plugins.spring.boot)
}

dependencies {
    implementation(project(":common"))

    implementation(libs.spring.boot.starter.web)
    implementation(libs.spring.boot.starter.data.jpa)
    implementation(libs.spring.boot.starter.validation)
    implementation(libs.spring.boot.starter.actuator)
    implementation(libs.spring.boot.starter.data.redis)
    implementation(libs.spring.boot.starter.cache)

    implementation(libs.flyway.core)
    runtimeOnly(libs.flyway.postgresql)
    runtimeOnly(libs.postgresql)
    runtimeOnly(libs.spanner.jdbc)

    implementation(libs.micrometer.prometheus)

    // Version comes from the BOM, not the dependency line.
    implementation(platform(libs.gcp.libraries.bom))
    implementation(libs.gcp.pubsub)

    testImplementation(libs.spring.boot.starter.test)
    testRuntimeOnly(libs.h2)
    testImplementation(libs.testcontainers.junit)
    testImplementation(libs.testcontainers.postgresql)
}

tasks.named<org.springframework.boot.gradle.tasks.bundling.BootJar>("bootJar") {
    archiveFileName = "video-service.jar"
}
