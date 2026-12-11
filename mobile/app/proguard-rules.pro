# R8 rules for the release build.

# Moshi generates adapters via KSP; the generated classes are looked up
# reflectively by name, so they must survive shrinking.
-keep class **JsonAdapter { *; }
-keepnames @com.squareup.moshi.JsonClass class *
-keepclassmembers @com.squareup.moshi.JsonClass class * {
    <init>(...);
    <fields>;
}

# Retrofit reads generic signatures off interface methods to work out what to
# deserialise. Stripping them makes every call return a raw type at runtime.
-keepattributes Signature, InnerClasses, EnclosingMethod
-keepattributes RuntimeVisibleAnnotations, RuntimeVisibleParameterAnnotations
-keep,allowobfuscation interface app.videoplatform.data.api.VideoPlatformApi

# Kotlin coroutines' internal service loader entries.
-keepclassmembers class kotlinx.coroutines.** { volatile <fields>; }

# Media3 selects decoders and extractors reflectively per container format.
# Without this, HLS playback fails at runtime in release only — the worst
# possible place to discover it.
-keep class androidx.media3.** { *; }
-dontwarn androidx.media3.**

# OkHttp/Okio reference optional platform APIs that are absent on Android.
-dontwarn okhttp3.internal.platform.**
-dontwarn org.conscrypt.**
-dontwarn org.bouncycastle.**
-dontwarn org.openjsse.**

# Keep line numbers so a release crash report is actually readable, but hide
# the original file name.
-keepattributes SourceFile,LineNumberTable
-renamesourcefileattribute SourceFile
