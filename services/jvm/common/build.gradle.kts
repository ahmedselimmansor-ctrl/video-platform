plugins {
    `java-library`
}

dependencies {
    api(libs.spring.boot.starter.web)
    api(libs.spring.boot.starter.validation)

    testImplementation(libs.spring.boot.starter.test)
}
