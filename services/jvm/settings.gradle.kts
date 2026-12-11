rootProject.name = "video-platform-jvm"

// identity-service and video-service share a toolchain, a dependency
// catalogue, and the generated protobuf stubs, so they live in one Gradle
// build rather than two. See docs/adr/0001-microservice-boundaries.md.
include("common")
include("identity-service")
include("video-service")

dependencyResolutionManagement {
    // Fail rather than silently falling back to a module-level repository: a
    // dependency resolved from an unexpected source is a supply-chain problem.
    repositoriesMode.set(RepositoriesMode.FAIL_ON_PROJECT_REPOS)
    repositories {
        mavenCentral()
    }
    // gradle/libs.versions.toml is picked up automatically as the `libs`
    // catalog. Declaring it explicitly here is a second import of the same
    // file, which Gradle rejects.
}
