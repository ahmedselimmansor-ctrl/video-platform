package app.videoplatform

import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.dynamicDarkColorScheme
import androidx.compose.material3.dynamicLightColorScheme
import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.ui.platform.LocalContext
import androidx.navigation.compose.NavHost
import androidx.navigation.compose.composable
import androidx.navigation.compose.rememberNavController
import android.os.Build
import androidx.compose.material3.darkColorScheme
import androidx.compose.material3.lightColorScheme
import app.videoplatform.ui.feed.FeedScreen
import app.videoplatform.ui.watch.WatchScreen
import dagger.hilt.android.AndroidEntryPoint

@AndroidEntryPoint
class MainActivity : ComponentActivity() {

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        // Edge-to-edge so the player can fill the screen without the system
        // bars carving out letterboxes.
        enableEdgeToEdge()

        setContent {
            VideoPlatformTheme {
                Surface {
                    val navController = rememberNavController()

                    NavHost(navController = navController, startDestination = "feed") {
                        composable("feed") {
                            FeedScreen(onVideoClick = { navController.navigate("watch/$it") })
                        }
                        composable("watch/{videoId}") { entry ->
                            WatchScreen(videoId = entry.arguments?.getString("videoId").orEmpty())
                        }
                    }
                }
            }
        }
    }
}

@androidx.compose.runtime.Composable
private fun VideoPlatformTheme(content: @androidx.compose.runtime.Composable () -> Unit) {
    val dark = isSystemInDarkTheme()
    val context = LocalContext.current

    // Material You on Android 12+, so the app picks up the user's wallpaper
    // palette instead of imposing a brand colour they did not choose.
    val colorScheme = when {
        Build.VERSION.SDK_INT >= Build.VERSION_CODES.S ->
            if (dark) dynamicDarkColorScheme(context) else dynamicLightColorScheme(context)
        dark -> darkColorScheme()
        else -> lightColorScheme()
    }

    MaterialTheme(colorScheme = colorScheme, content = content)
}
