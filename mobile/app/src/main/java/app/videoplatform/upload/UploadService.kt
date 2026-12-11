package app.videoplatform.upload

import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.Build
import android.os.IBinder
import androidx.core.app.NotificationCompat
import app.videoplatform.MainActivity
import app.videoplatform.R
import dagger.hilt.android.AndroidEntryPoint
import javax.inject.Inject
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch

/**
 * Runs a resumable upload in the foreground.
 *
 * A 4 GB upload cannot live in an Activity or a ViewModel: the user will switch
 * apps, and Android will happily kill a backgrounded process mid-transfer. A
 * foreground service with a visible notification is the only way the platform
 * lets long-running user-initiated work survive that.
 *
 * WorkManager would be the alternative, but it is built around deferrable work
 * — the system decides when to run it. An upload the user just started is not
 * deferrable; they are watching the progress bar.
 */
@AndroidEntryPoint
class UploadService : Service() {

    @Inject
    lateinit var uploader: ResumableUploader

    private val job = SupervisorJob()
    private val scope = CoroutineScope(Dispatchers.IO + job)

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        val fileUri = intent?.getStringExtra(EXTRA_FILE_URI)?.let(Uri::parse)
        val title = intent?.getStringExtra(EXTRA_TITLE).orEmpty()

        if (fileUri == null) {
            stopSelf(startId)
            return START_NOT_STICKY
        }

        createNotificationChannel()
        startForeground(NOTIFICATION_ID, buildNotification(progress = 0, title = title))

        scope.launch {
            runCatching {
                uploader.upload(fileUri, title) { percent ->
                    notificationManager().notify(
                        NOTIFICATION_ID,
                        buildNotification(percent, title),
                    )
                }
            }.onFailure { error ->
                notificationManager().notify(
                    NOTIFICATION_ID,
                    buildFailureNotification(title, error.message),
                )
            }

            // stopSelf(startId) rather than stopSelf(): if a second upload was
            // queued while this one ran, stopping unconditionally would kill it
            // too.
            stopSelf(startId)
        }

        // NOT_STICKY: on a process kill, do not have the system restart us with
        // a null intent. The upload session is resumable, so the right recovery
        // is the user tapping resume, not a blind restart with no file to send.
        return START_NOT_STICKY
    }

    override fun onDestroy() {
        scope.cancel()
        job.cancel()
        super.onDestroy()
    }

    private fun createNotificationChannel() {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.O) return

        val channel = NotificationChannel(
            CHANNEL_ID,
            getString(R.string.upload_notification_channel),
            // LOW: the notification is required by the platform for a
            // foreground service, but it should not buzz the device.
            NotificationManager.IMPORTANCE_LOW,
        ).apply {
            setShowBadge(false)
        }
        notificationManager().createNotificationChannel(channel)
    }

    private fun buildNotification(progress: Int, title: String): android.app.Notification {
        val openApp = PendingIntent.getActivity(
            this,
            0,
            Intent(this, MainActivity::class.java),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT,
        )

        return NotificationCompat.Builder(this, CHANNEL_ID)
            .setContentTitle(getString(R.string.upload_in_progress))
            .setContentText(title)
            .setSmallIcon(android.R.drawable.stat_sys_upload)
            .setProgress(100, progress, progress == 0)
            .setOngoing(true)
            .setContentIntent(openApp)
            .setPriority(NotificationCompat.PRIORITY_LOW)
            .build()
    }

    private fun buildFailureNotification(title: String, reason: String?): android.app.Notification =
        NotificationCompat.Builder(this, CHANNEL_ID)
            .setContentTitle(getString(R.string.upload_failed))
            .setContentText(reason ?: title)
            // Not ongoing, so the user can dismiss it — and no progress bar,
            // which would imply the upload is still running.
            .setOngoing(false)
            .setSmallIcon(android.R.drawable.stat_notify_error)
            .setPriority(NotificationCompat.PRIORITY_DEFAULT)
            .build()

    private fun notificationManager(): NotificationManager =
        getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager

    companion object {
        private const val CHANNEL_ID = "video_platform_uploads"
        private const val NOTIFICATION_ID = 1001

        const val EXTRA_FILE_URI = "file_uri"
        const val EXTRA_TITLE = "title"

        /** Starts an upload. Safe to call from an Activity or a ViewModel. */
        fun start(context: Context, fileUri: Uri, title: String) {
            val intent = Intent(context, UploadService::class.java).apply {
                putExtra(EXTRA_FILE_URI, fileUri.toString())
                putExtra(EXTRA_TITLE, title)
            }
            // startForegroundService, not startService: from Android O a
            // background start of a plain service throws.
            context.startForegroundService(intent)
        }
    }
}
