plugins {
    java
    alias(libs.plugins.spring.boot) apply false
    alias(libs.plugins.spring.dependency.management) apply false
}

allprojects {
    group = "app.videoplatform"
    version = System.getenv("IMAGE_TAG") ?: "dev"
}

// Read out of the catalogue here, at the root, because the `libs` accessor is
// not available inside a `subprojects {}` block.
val springBootVersion: String = libs.versions.springBoot.get()

subprojects {
    apply(plugin = "java")
    apply(plugin = "io.spring.dependency-management")

    java {
        toolchain {
            languageVersion = JavaLanguageVersion.of(21)
        }
    }

    tasks.withType<JavaCompile>().configureEach {
        options.encoding = "UTF-8"
        // -parameters keeps constructor parameter names in the bytecode, which
        // is what lets Spring bind @ConfigurationProperties and JSON records
        // without repeating every name in an annotation.
        //
        // -Xlint:all without -Werror: warnings are worth seeing, but a new JDK
        // introducing a deprecation should not break the build on upgrade day.
        options.compilerArgs.addAll(listOf("-parameters", "-Xlint:all"))
    }

    tasks.withType<Test>().configureEach {
        useJUnitPlatform()
        testLogging {
            events("passed", "skipped", "failed")
            showExceptions = true
            showStackTraces = true
            exceptionFormat = org.gradle.api.tasks.testing.logging.TestExceptionFormat.FULL
        }
    }

    // The BOM is what lets every module declare Spring artifacts without a
    // version, so a Boot upgrade is a one-line change in the catalogue.
    the<io.spring.gradle.dependencymanagement.dsl.DependencyManagementExtension>().apply {
        imports {
            mavenBom("org.springframework.boot:spring-boot-dependencies:$springBootVersion")
        }
    }

    dependencies {
        // Gradle ships its own junit-platform-launcher, and it is older than
        // the engine the Boot BOM pulls in. The mismatch surfaces as
        // "OutputDirectoryProvider not available" at discovery time rather
        // than as a version conflict, which is a genuinely confusing error.
        // Declaring the launcher puts it under the BOM's version management
        // alongside the engine.
        "testRuntimeOnly"("org.junit.platform:junit-platform-launcher")
    }
}
