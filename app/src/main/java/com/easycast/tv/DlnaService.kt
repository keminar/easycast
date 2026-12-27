package com.easycast.tv

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.Service
import android.content.Context
import android.content.Intent
import android.hardware.display.DisplayManager
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.net.wifi.WifiManager
import android.os.Build
import android.os.Handler
import android.os.IBinder
import android.os.Looper
import android.os.PowerManager
import android.os.SystemClock
import android.view.Display
import androidx.media3.common.C
import androidx.media3.common.MediaItem
import androidx.media3.common.PlaybackException
import androidx.media3.common.PlaybackParameters
import androidx.media3.common.Player
import androidx.media3.common.Timeline
import androidx.media3.common.VideoSize
import androidx.media3.datasource.DefaultDataSource
import androidx.media3.datasource.DefaultHttpDataSource
import androidx.media3.exoplayer.DefaultLoadControl
import androidx.media3.exoplayer.ExoPlayer
import androidx.media3.exoplayer.analytics.AnalyticsListener
import androidx.media3.exoplayer.source.DefaultMediaSourceFactory

/**
 * Keeps the DLNA renderer alive in the background (and after boot) so the TV shows up in
 * the cast list even when the UI is closed. Owns the player; [MainActivity] only attaches
 * a surface to it.
 */
class DlnaService : Service(), RendererListener {

    interface Ui {
        fun onStatus(text: String?)
        fun onAspect(aspect: Float)
        fun onPlaybackActive(active: Boolean)
        fun onVideoOutputChanged(mediaId: String?)
        fun onFirstVideoFrame(mediaId: String, output: Any, renderTimeMs: Long)
    }

    companion object {
        @Volatile var instance: DlnaService? = null
        private const val CHANNEL = "easycast"
        const val DEFAULT_NAME = "EasyCast"
        /** Status meaning "idle, nothing to report"; any other idle status is a notice for the user. */
        const val IDLE_STATUS = "\u0000idle"
        private const val PREFS = "easycast"
        private const val KEY_NAME = "device_name"
        const val MAX_NAME_LENGTH = DlnaRenderer.MAX_NAME_LENGTH
        private const val KEY_PIN = "web_pin"
        private const val KEY_CASTS = "recent_casts"
        private const val MAX_CASTS = 5

        /** How long to stay reachable after the screen turns off, so a cast can still wake the TV. */
        private const val SCREEN_OFF_GRACE_MS = 10 * 60 * 1000L
    }

    var deviceName: String = DEFAULT_NAME
        private set

    /** Code needed by the browser page that pushes URLs to this TV; created once, shown on screen. */
    var webPin: String = ""
        private set

    /** One received cast: when it arrived and the stream URL the phone sent. */
    data class Cast(val time: Long, val url: String)

    /** The last few cast URLs, newest first. Kept on disk so they survive a restart. */
    fun recentCasts(): List<Cast> =
        (getSharedPreferences(PREFS, MODE_PRIVATE).getString(KEY_CASTS, null) ?: "")
            .lines()
            .mapNotNull { line ->
                val time = line.substringBefore('|', "").toLongOrNull() ?: return@mapNotNull null
                val url = line.substringAfter('|', "").takeIf { it.isNotEmpty() } ?: return@mapNotNull null
                Cast(time, url)
            }

    private fun recordCast(url: String) {
        val list = listOf(Cast(System.currentTimeMillis(), url)) + recentCasts().filter { it.url != url }
        getSharedPreferences(PREFS, MODE_PRIVATE).edit()
            .putString(KEY_CASTS, list.take(MAX_CASTS).joinToString("\n") { "${it.time}|${it.url}" })
            .apply()
    }

    private val main = Handler(Looper.getMainLooper())
    lateinit var player: ExoPlayer
        private set
    private lateinit var renderer: DlnaRenderer
    private var multicastLock: WifiManager.MulticastLock? = null
    // Partial wake lock (CPU stays up so SSDP can answer) plus the multicast lock. Both are held only
    // while the app really needs to be reachable — see applyPowerLocks(). Holding them through a whole
    // idle night keeps Android from ever sleeping; this TV's own standby then powers the panel down
    // behind Android's back, leaving a black screen whose power key does nothing.
    private var discoveryWakeLock: PowerManager.WakeLock? = null
    private var locksHeld = false
    private var wasInteractive = true
    private var awakeUntil = 0L
    private var lastActive = false
    private var currentUri: String? = null
    private var pausedAt = 0L

    /** Set by the activity; main thread only. */
    var ui: Ui? = null
    var status: String? = null
        private set
    var aspect = 0f
        private set
    var videoMediaId: String? = null
        private set
    private var nextMediaId = 0L

    // Snapshot for the DLNA threads (ExoPlayer may only be touched on the main thread).
    @Volatile private var cState = "STOPPED"
    @Volatile private var cPos = 0L
    @Volatile private var cDur = 0L
    @Volatile private var cSeekable = false
    @Volatile private var cSpeed = SpeedPolicy.NORMAL

    override fun onCreate() {
        super.onCreate()
        startForeground(1, buildNotification())

        val http = DefaultHttpDataSource.Factory()
            .setUserAgent("Mozilla/5.0 (Linux; Android 8.0.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/80.0 Mobile Safari/537.36")
            .setAllowCrossProtocolRedirects(true)
            .setConnectTimeoutMs(8000)
            .setReadTimeoutMs(8000)
        // Small buffers keep live-stream latency low.
        val loadControl = DefaultLoadControl.Builder()
            .setBufferDurationsMs(1000, 8000, 500, 1000)
            .build()
        player = ExoPlayer.Builder(this)
            // DefaultDataSource routes http(s) to `http` and rtmp:// to the RTMP data source.
            .setMediaSourceFactory(DefaultMediaSourceFactory(DefaultDataSource.Factory(this, http)))
            .setLoadControl(loadControl)
            .build()
        player.addListener(object : Player.Listener {
            override fun onPlaybackStateChanged(state: Int) {
                when (state) {
                    Player.STATE_BUFFERING -> AppLog.i("播放器：缓冲中…")
                    Player.STATE_READY -> AppLog.i("播放器：已就绪，开始出画面")
                    Player.STATE_ENDED -> AppLog.i("播放器：播放结束")
                }
                if (state == Player.STATE_READY) setStatus(null)
            }

            override fun onVideoSizeChanged(size: VideoSize) {
                updateVideoAspect(size)
                if (size.width > 0) {
                    val rotation = if (size.unappliedRotationDegrees % 180 != 0) "（旋转）" else ""
                    AppLog.i("视频画面 ${size.width}x${size.height}$rotation")
                }
            }

            override fun onPlayerError(error: PlaybackException) {
                if (player.playerError !== error) return
                clearVideoOutput()
                val cause = error.cause?.message ?: error.message
                AppLog.e("播放失败 ${error.errorCodeName}: $cause")
                setStatus("播放失败：${error.errorCodeName}\n请回到抖音重新点击投屏")
            }
        })
        player.addAnalyticsListener(object : AnalyticsListener {
            private val window = Timeline.Window()

            override fun onRenderedFirstFrame(
                eventTime: AnalyticsListener.EventTime,
                output: Any,
                renderTimeMs: Long,
            ) {
                val mediaId = videoMediaId ?: return
                if (eventTime.mediaPeriodId == null ||
                    eventTime.windowIndex !in 0 until eventTime.timeline.windowCount ||
                    eventTime.timeline.getWindow(eventTime.windowIndex, window).mediaItem.mediaId != mediaId
                ) return
                if (aspect == 0f) updateVideoAspect(player.videoSize)
                ui?.onFirstVideoFrame(mediaId, output, renderTimeMs)
            }
        })

        val wifi = applicationContext.getSystemService(WIFI_SERVICE) as WifiManager
        multicastLock = wifi.createMulticastLock("easycast").apply { setReferenceCounted(false) }
        discoveryWakeLock = (getSystemService(POWER_SERVICE) as PowerManager).newWakeLock(
            PowerManager.PARTIAL_WAKE_LOCK, "easycast:discovery"
        ).apply { setReferenceCounted(false) }
        awakeUntil = SystemClock.elapsedRealtime() + SCREEN_OFF_GRACE_MS
        applyPowerLocks(true)

        deviceName = getSharedPreferences(PREFS, MODE_PRIVATE)
            .getString(KEY_NAME, null)?.takeIf { it.isNotBlank() } ?: DEFAULT_NAME
        val prefs = getSharedPreferences(PREFS, MODE_PRIVATE)
        webPin = prefs.getString(KEY_PIN, null)?.takeIf { it.length == 4 }
            ?: (1000..9999).random().toString().also {
                prefs.edit().putString(KEY_PIN, it).apply()
            }
        renderer = DlnaRenderer(this, deviceName, webPin, this)
        renderer.start()
        AppLog.i("服务已启动：设备名 $deviceName，IP ${renderer.localIp}")
        watchNetwork()
        setStatus(idleText())
        instance = this
        main.post(ticker)
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int) = START_STICKY

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onDestroy() {
        instance = null
        clearVideoOutput()
        ui = null
        main.removeCallbacksAndMessages(null)
        networkCallback?.let {
            try {
                (getSystemService(Context.CONNECTIVITY_SERVICE) as ConnectivityManager).unregisterNetworkCallback(it)
            } catch (_: IllegalArgumentException) {
            }
        }
        renderer.stop()
        player.release()
        applyPowerLocks(false)
        super.onDestroy()
    }

    // ---- helpers ----

    private fun buildNotification(): Notification {
        val nm = getSystemService(NOTIFICATION_SERVICE) as NotificationManager
        if (Build.VERSION.SDK_INT >= 26) {
            nm.createNotificationChannel(
                NotificationChannel(CHANNEL, "投屏接收", NotificationManager.IMPORTANCE_MIN)
            )
        }
        return Notification.Builder(this, CHANNEL)
            .setSmallIcon(android.R.drawable.ic_media_play)
            .setContentTitle("简易投屏接收中")
            .setContentText("可在抖音中选择本设备投屏")
            .build()
    }

    private var networkCallback: ConnectivityManager.NetworkCallback? = null

    /** Rebuild the DLNA sockets when Wi-Fi/Ethernet drops and comes back (even with the same IP). */
    private fun watchNetwork() {
        val cm = getSystemService(Context.CONNECTIVITY_SERVICE) as ConnectivityManager
        val cb = object : ConnectivityManager.NetworkCallback() {
            override fun onAvailable(network: Network) {
                AppLog.i("网络已连接")
                main.removeCallbacks(netChanged)
                main.postDelayed(netChanged, 1500)
            }

            override fun onLost(network: Network) {
                AppLog.w("网络已断开")
                main.post {
                    renderer.onNetworkLost()
                    if (cm.activeNetwork == null && player.playbackState == Player.STATE_IDLE) {
                        setStatus("网络已断开，等待重新连接 Wi-Fi 或网线…")
                    }
                }
            }
        }
        networkCallback = cb
        cm.registerNetworkCallback(NetworkRequest.Builder().build(), cb)
    }

    private val netChanged = Runnable {
        Thread {
            renderer.onNetworkChanged()
            main.post { if (player.playbackState == Player.STATE_IDLE) setStatus(idleText()) }
        }.start()
    }

    /** Name of the network the TV is on: the Wi-Fi SSID, or "有线网络" for Ethernet. */
    @Suppress("DEPRECATION")
    fun networkLabel(): String {
        val cm = getSystemService(Context.CONNECTIVITY_SERVICE) as ConnectivityManager
        val caps = cm.activeNetwork?.let { cm.getNetworkCapabilities(it) } ?: return "未连接"
        return when {
            caps.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET) -> "有线网络"
            caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) -> {
                val wifi = applicationContext.getSystemService(WIFI_SERVICE) as WifiManager
                val ssid = wifi.connectionInfo?.ssid?.trim('"')
                if (ssid.isNullOrEmpty() || ssid == "<unknown ssid>") "Wi-Fi（名称未知）" else "Wi-Fi：$ssid"
            }
            else -> "其他网络"
        }
    }

    val localIp: String get() = renderer.localIp

    /**
     * Idle status: [IDLE_STATUS] when all is well (the activity draws device name, network and IP itself),
     * or a short notice shown under the header when there is no network.
     */
    fun idleText() =
        if (renderer.localIp == "0.0.0.0") "网络未连接，等待连接 Wi-Fi 或网线…" else IDLE_STATUS

    /** Replaces the web PIN with a new random one (different from the old). The old one stops working at once. */
    fun regeneratePin(reason: String = "手动更换") {
        val pin = PinPolicy.newPin(webPin)
        getSharedPreferences(PREFS, MODE_PRIVATE).edit()
            .putString(KEY_PIN, pin).apply()
        webPin = pin
        renderer.webPin = pin
        AppLog.i("网页口令已更换（$reason）")
        if (player.playbackState == Player.STATE_IDLE) setStatus(idleText()) // redraws the header with the new PIN
    }

    /** Saves the new name and re-announces the device under it. Main thread. */
    fun renameDevice(newName: String) {
        val name = newName.trim().take(MAX_NAME_LENGTH)
        if (name.isEmpty() || name == deviceName) return
        deviceName = name
        getSharedPreferences(PREFS, MODE_PRIVATE).edit().putString(KEY_NAME, name).apply()
        renderer.friendlyName = name
        // Network I/O must stay off the main thread; byebye + alive makes controllers refresh the name.
        // The short pause lets the web request that asked for the rename finish writing its reply
        // before restart() closes the server socket.
        AppLog.i("设备名已改为：$name")
        Thread {
            try { Thread.sleep(400) } catch (_: InterruptedException) {}
            renderer.restart()
        }.start()
        if (player.playbackState == Player.STATE_IDLE) setStatus(idleText())
    }

    private fun setStatus(text: String?) {
        status = text
        ui?.onStatus(text)
    }

    private fun bringUiToFront() {
        wakeScreenIfAsleep()
        startActivity(
            Intent(this, MainActivity::class.java).addFlags(
                Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_REORDER_TO_FRONT
            )
        )
    }

    /**
     * A cast can arrive while the TV is asleep: briefly wake the panel so the video is seen.
     *
     * Checks the display itself, not only [PowerManager.isInteractive]: this TV can power its panel
     * down while Android still believes the screen is on, and in that state a plain activity start is
     * invisible (looks like a black screen). ACQUIRE_CAUSES_WAKEUP forces the panel back on.
     */
    @Suppress("DEPRECATION")
    private fun wakeScreenIfAsleep() {
        val pm = getSystemService(POWER_SERVICE) as PowerManager
        val dm = getSystemService(DISPLAY_SERVICE) as DisplayManager
        val displayOn = dm.getDisplay(Display.DEFAULT_DISPLAY)?.state == Display.STATE_ON
        if (!pm.isInteractive || !displayOn) {
            pm.newWakeLock(
                PowerManager.SCREEN_BRIGHT_WAKE_LOCK or PowerManager.ACQUIRE_CAUSES_WAKEUP,
                "easycast:cast-wake"
            ).apply { setReferenceCounted(false) }.acquire(10_000)
        }
    }

    /**
     * Holds the partial + multicast locks only while this app must be reachable: screen on, playing, or
     * within [SCREEN_OFF_GRACE_MS] after the screen went off (a cast right then can still wake the TV).
     * Afterwards they are released so Android sleeps normally — that is what keeps the panel and the
     * power key in sync. Main thread.
     */
    private fun applyPowerLocks(on: Boolean) {
        if (on == locksHeld) return
        val wl = discoveryWakeLock ?: return
        val mc = multicastLock ?: return
        try {
            if (on) {
                wl.acquire()
                mc.acquire()
            } else {
                if (wl.isHeld) wl.release()
                if (mc.isHeld) mc.release()
            }
            locksHeld = on
        } catch (e: RuntimeException) {
            AppLog.w("切换唤醒锁失败：${e.message}")
        }
    }

    /** True while a video is loaded and meant to be playing, i.e. the screen should stay on. */
    fun isPlaybackActive(): Boolean =
        player.playWhenReady &&
            (player.playbackState == Player.STATE_BUFFERING || player.playbackState == Player.STATE_READY)

    fun stopPlayback() {
        AppLog.i("停止播放")
        clearVideoOutput()
        player.stop()
        player.clearMediaItems()
        pausedAt = 0
        setStatus(idleText())
    }

    fun pausePlayback() {
        if (player.playbackState == Player.STATE_IDLE) return
        AppLog.i("暂停")
        player.playWhenReady = false
        pausedAt = SystemClock.elapsedRealtime()
        if (player.playbackState == Player.STATE_READY) setStatus("⏸ 已暂停")
    }

    fun resumePlayback() {
        if (player.playbackState == Player.STATE_IDLE && currentUri == null) return
        val live = player.isCurrentMediaItemLive || player.duration == C.TIME_UNSET
        val uri = currentUri
        // A paused live stream is stale after a few seconds: reload to jump back to the live edge.
        if (uri != null && player.playerError != null) {
            openMedia(uri, autoPlay = true)
            setStatus("正在加载直播…")
        } else if (pausedAt > 0 && live && uri != null && SystemClock.elapsedRealtime() - pausedAt > 5000) {
            openMedia(uri, autoPlay = true)
            setStatus("正在回到直播…")
        }
        pausedAt = 0
        AppLog.i("继续播放")
        player.playWhenReady = true
        if (player.playbackState == Player.STATE_READY) setStatus(null)
    }

    fun togglePlayPause() {
        if (player.playbackState == Player.STATE_IDLE) return
        if (player.playWhenReady) pausePlayback() else resumePlayback()
    }

    private val ticker = object : Runnable {
        override fun run() {
            cState = when (player.playbackState) {
                Player.STATE_BUFFERING -> "TRANSITIONING"
                Player.STATE_READY -> if (player.playWhenReady) "PLAYING" else "PAUSED_PLAYBACK"
                else -> "STOPPED"
            }
            cPos = player.currentPosition.coerceAtLeast(0)
            cDur = if (player.duration == C.TIME_UNSET) 0 else player.duration
            cSeekable = player.playbackState != Player.STATE_IDLE && player.isCurrentMediaItemSeekable
            cSpeed = SpeedPolicy.clamp(player.playbackParameters.speed)
            // Tell the activity when to hold/release FLAG_KEEP_SCREEN_ON (only while really playing).
            val active = isPlaybackActive()
            if (active != lastActive) {
                lastActive = active
                ui?.onPlaybackActive(active)
            }
            // Keep the CPU up only while the screen is on, while playing, or shortly after it went off;
            // otherwise let the TV sleep like any other app (see applyPowerLocks).
            val interactive = (getSystemService(POWER_SERVICE) as PowerManager).isInteractive
            if (wasInteractive && !interactive) {
                awakeUntil = SystemClock.elapsedRealtime() + SCREEN_OFF_GRACE_MS
            }
            wasInteractive = interactive
            applyPowerLocks(interactive || active || SystemClock.elapsedRealtime() < awakeUntil)
            main.postDelayed(this, 500)
        }
    }

    // ---- RendererListener (called from DLNA threads) ----

    override fun onSetUri(uri: String) {
        main.post {
            load(uri, autoPlay = false)
            bringUiToFront()
        }
    }

    /**
     * Load a stream. A phone's SetAVTransportURI waits for its own Play command ([autoPlay] false);
     * replaying from the on-screen list starts right away.
     */
    private fun load(url: String, autoPlay: Boolean) {
        currentUri = url
        recordCast(url)
        pausedAt = 0
        openMedia(url, autoPlay)
        setStatus("正在加载直播…")
    }

    private fun openMedia(url: String, autoPlay: Boolean) {
        clearVideoOutput()
        val mediaId = "cast-${++nextMediaId}"
        videoMediaId = mediaId
        player.setMediaItem(MediaItem.Builder().setUri(url).setMediaId(mediaId).build())
        ui?.onVideoOutputChanged(mediaId)
        player.playWhenReady = autoPlay
        player.prepare()
    }

    private fun clearVideoOutput() {
        videoMediaId = null
        aspect = 0f
        ui?.onVideoOutputChanged(null)
    }

    private fun updateVideoAspect(size: VideoSize) {
        val w = size.width * size.pixelWidthHeightRatio
        val h = size.height.toFloat()
        val rotated = size.unappliedRotationDegrees % 180 != 0
        aspect = if (w <= 0f || h <= 0f) 0f else if (rotated) h / w else w / h
        ui?.onAspect(aspect)
    }

    /** Play a URL from the recent-casts list again. Main thread. */
    fun replay(url: String) {
        AppLog.i("重新播放：$url")
        load(url, autoPlay = true)
    }

    override fun onPlay() {
        main.post { resumePlayback() }
    }

    override fun onPause() {
        main.post { pausePlayback() }
    }

    override fun onStop() {
        main.post { stopPlayback() }
    }

    override fun onSeek(ms: Long) {
        main.post { if (player.isCurrentMediaItemSeekable) player.seekTo(ms) }
    }

    override fun onSpeed(speed: Float) {
        main.post { setSpeed(speed) }
    }

    /** Set playback speed while keeping the original pitch. Main thread. */
    fun setSpeed(speed: Float): Float {
        val s = SpeedPolicy.clamp(speed)
        player.playbackParameters = PlaybackParameters(s)
        cSpeed = s
        AppLog.i("播放倍速：${SpeedPolicy.format(s)}")
        return s
    }

    /** Move to the next preset speed up or down (remote control). Main thread. */
    fun stepSpeed(up: Boolean): Float = setSpeed(SpeedPolicy.next(cSpeed, up))

    /** Renaming touches prefs and re-announces over the network, so it hops to the main thread. */
    override fun onRename(name: String) {
        main.post { renameDevice(name) }
    }

    /**
     * Jump forward or back by [deltaMs] (negative = back). Main thread.
     * Returns false when the current stream cannot be seeked (live streams, no Range support).
     */
    fun seekBy(deltaMs: Long): Boolean {
        if (player.playbackState == Player.STATE_IDLE || !player.isCurrentMediaItemSeekable) return false
        val dur = player.duration
        var target = (player.currentPosition + deltaMs).coerceAtLeast(0)
        // Stay a second short of the end so a seek to "the end" does not just stop playback.
        if (dur != C.TIME_UNSET) target = target.coerceAtMost((dur - 1000).coerceAtLeast(0))
        player.seekTo(target)
        return true
    }

    override fun recentUrls() = recentCasts().map { it.time to it.url }

    override fun transportState() = cState
    override fun positionMs() = cPos
    override fun durationMs() = cDur
    override fun seekable() = cSeekable
    override fun playbackSpeed() = cSpeed
}
