// Root build script.
//
// Plugins are declared with `apply false` so their versions resolve once here
// and each module opts in. Applying them at the root would put the Android
// plugin on a project that has no sources.
plugins {
    alias(libs.plugins.android.application) apply false
    alias(libs.plugins.kotlin.android) apply false
    alias(libs.plugins.kotlin.compose) apply false
    alias(libs.plugins.ksp) apply false
    alias(libs.plugins.hilt) apply false
}
