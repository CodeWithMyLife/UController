package com.universal.controller

import android.annotation.SuppressLint
import android.content.ComponentName
import android.content.Intent
import android.content.pm.PackageManager
import android.graphics.Bitmap
import android.graphics.Canvas
import android.graphics.drawable.BitmapDrawable
import android.graphics.drawable.Drawable
import android.hardware.input.InputManager
import android.net.Uri
import android.os.Build
import android.os.Handler
import android.provider.Settings
import android.view.KeyEvent
import android.view.MotionEvent
import androidx.core.content.FileProvider
import io.flutter.embedding.android.FlutterActivity
import io.flutter.embedding.engine.FlutterEngine
import io.flutter.plugin.common.BinaryMessenger
import io.flutter.plugin.common.MethodChannel
import io.flutter.plugin.common.StandardMethodCodec
import org.flame_engine.gamepads_android.GamepadsCompatibleActivity
import java.io.ByteArrayOutputStream
import java.io.File

class MainActivity : FlutterActivity(), GamepadsCompatibleActivity {
    private val channel = "com.universal.controller/process_icons"
    private val systemColorsChannel = "com.universal.controller/system_colors"
    private val updateInstallerChannel = "com.universal.controller/update_installer"
    private val keepAliveChannel = "com.universal.controller/keep_alive"
    private val iconSize = 256
    private val installPermissionRequestCode = 2101
    private val notificationPermissionRequestCode = 2102
    private val updateDirectory = "ucontroller_updates"
    private var installPermissionResult: MethodChannel.Result? = null
    private var cleanupUpdatePackageOnResume = false
    private var gamepadKeyListener: ((KeyEvent) -> Boolean)? = null
    private var gamepadMotionListener: ((MotionEvent) -> Boolean)? = null

    override fun dispatchKeyEvent(event: KeyEvent): Boolean {
        if (gamepadKeyListener?.invoke(event) == true) return true
        return super.dispatchKeyEvent(event)
    }

    override fun dispatchGenericMotionEvent(event: MotionEvent): Boolean {
        if (gamepadMotionListener?.invoke(event) == true) return true
        return super.dispatchGenericMotionEvent(event)
    }

    override fun registerInputDeviceListener(
        listener: InputManager.InputDeviceListener,
        handler: Handler?,
    ) {
        val inputManager = getSystemService(INPUT_SERVICE) as InputManager
        inputManager.registerInputDeviceListener(listener, handler)
    }

    override fun registerKeyEventHandler(handler: (KeyEvent) -> Boolean) {
        gamepadKeyListener = handler
    }

    override fun registerMotionEventHandler(handler: (MotionEvent) -> Boolean) {
        gamepadMotionListener = handler
    }

    override fun configureFlutterEngine(flutterEngine: FlutterEngine) {
        super.configureFlutterEngine(flutterEngine)
        cleanupUpdatePackage()
        val messenger = flutterEngine.dartExecutor.binaryMessenger
        // Concurrent background pool: icon decode + PNG compression are
        // CPU-heavy and must stay off the UI thread, and the PackageManager
        // lookups are independent + thread-safe, so parallelism is a win.
        val taskQueue = messenger.makeBackgroundTaskQueue(
            BinaryMessenger.TaskQueueOptions().setIsSerial(false)
        )
        MethodChannel(messenger, channel, StandardMethodCodec.INSTANCE, taskQueue)
            .setMethodCallHandler { call, result ->
                val pkg = call.argument<String>("package")
                when (call.method) {
                    "getIcon" ->
                        result.success(if (pkg.isNullOrEmpty()) null else iconPng(pkg))
                    "getName" ->
                        result.success(if (pkg.isNullOrEmpty()) null else appLabel(pkg))
                    else -> result.notImplemented()
                }
            }

        MethodChannel(messenger, systemColorsChannel).setMethodCallHandler { call, result ->
            when (call.method) {
                "getAccentColor" -> result.success(systemAccentColor())
                else -> result.notImplemented()
            }
        }

        MethodChannel(messenger, updateInstallerChannel).setMethodCallHandler { call, result ->
            when (call.method) {
                "requestInstallPermission" -> requestInstallPermission(result)
                "installUpdatePackage" ->
                    installUpdatePackage(call.argument<String>("path"), result)
                else -> result.notImplemented()
            }
        }

        MethodChannel(messenger, keepAliveChannel).setMethodCallHandler { call, result ->
            when (call.method) {
                "setEnabled" -> {
                    val enabled = call.argument<Boolean>("enabled") == true
                    if (enabled &&
                        Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU &&
                        checkSelfPermission(android.Manifest.permission.POST_NOTIFICATIONS) !=
                            PackageManager.PERMISSION_GRANTED
                    ) {
                        requestPermissions(
                            arrayOf(android.Manifest.permission.POST_NOTIFICATIONS),
                            notificationPermissionRequestCode
                        )
                    }
                    runCatching { KeepAliveService.setEnabled(this, enabled) }
                        .onSuccess { result.success(null) }
                        .onFailure { result.error("keep_alive_failed", it.message, null) }
                }
                "isEnabled" -> result.success(KeepAliveService.isEnabled(this))
                "isIgnoringBatteryOptimizations" ->
                    result.success(isIgnoringBatteryOptimizations())
                "requestIgnoreBatteryOptimizations" ->
                    result.success(requestIgnoreBatteryOptimizations())
                "openAutoStartSettings" -> result.success(openAutoStartSettings())
                "openNotificationSettings" -> {
                    runCatching {
                        startActivity(
                            Intent(Settings.ACTION_APP_NOTIFICATION_SETTINGS)
                                .putExtra(Settings.EXTRA_APP_PACKAGE, packageName)
                        )
                    }
                    result.success(null)
                }
                "areNotificationsEnabled" -> result.success(areNotificationsEnabled())
                else -> result.notImplemented()
            }
        }
    }

    private fun isIgnoringBatteryOptimizations(): Boolean {
        val powerManager = getSystemService(POWER_SERVICE) as android.os.PowerManager
        return powerManager.isIgnoringBatteryOptimizations(packageName)
    }

    private fun requestIgnoreBatteryOptimizations(): Boolean {
        return try {
            @SuppressLint("BatteryLife")
            val intent = Intent(
                Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS,
                Uri.parse("package:$packageName")
            )
            startActivity(intent)
            true
        } catch (_: Exception) {
            // Some OEMs strip this intent; fall back to the app details page.
            openAppDetailsSettings()
        }
    }

    /// Best-effort jump to the OEM auto-start / background-management page.
    /// ColorOS, MIUI, HarmonyOS, OriginOS etc. all gate background survival
    /// behind a manual "allow auto-launch" toggle; there is no public API,
    /// so try each known component in turn.
    private fun openAutoStartSettings(): Boolean {
        val candidates = listOf(
            // OPPO / ColorOS
            ComponentName("com.coloros.safecenter", "com.coloros.safecenter.permission.startup.StartupAppListActivity"),
            ComponentName("com.coloros.safecenter", "com.coloros.safecenter.startupapp.StartupAppListActivity"),
            ComponentName("com.oplus.safecenter", "com.oplus.safecenter.permission.startup.StartupAppListActivity"),
            ComponentName("com.oppo.safe", "com.oppo.safe.permission.startup.StartupAppListActivity"),
            // Xiaomi / MIUI / HyperOS
            ComponentName("com.miui.securitycenter", "com.miui.permcenter.autostart.AutoStartManagementActivity"),
            // Huawei / HarmonyOS
            ComponentName("com.huawei.systemmanager", "com.huawei.systemmanager.startupmgr.ui.StartupNormalAppListActivity"),
            ComponentName("com.huawei.systemmanager", "com.huawei.systemmanager.appcontrol.activity.StartupAppControlActivity"),
            // vivo / OriginOS
            ComponentName("com.vivo.permissionmanager", "com.vivo.permissionmanager.activity.BgStartUpManagerActivity"),
            ComponentName("com.iqoo.secure", "com.iqoo.secure.ui.phoneoptimize.BgStartUpManager"),
            // Samsung
            ComponentName("com.samsung.android.lool", "com.samsung.android.sm.ui.battery.BatteryActivity"),
            // Honor
            ComponentName("com.hihonor.systemmanager", "com.hihonor.systemmanager.startupmgr.ui.StartupNormalAppListActivity"),
        )
        for (component in candidates) {
            try {
                val intent = Intent().apply {
                    this.component = component
                    addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                }
                startActivity(intent)
                return true
            } catch (_: Exception) {
                // Try the next candidate.
            }
        }
        return openAppDetailsSettings()
    }

    private fun openAppDetailsSettings(): Boolean {
        return try {
            startActivity(
                Intent(
                    Settings.ACTION_APPLICATION_DETAILS_SETTINGS,
                    Uri.parse("package:$packageName")
                )
            )
            true
        } catch (_: Exception) {
            false
        }
    }

    private fun areNotificationsEnabled(): Boolean {
        val manager = getSystemService(NOTIFICATION_SERVICE) as android.app.NotificationManager
        return if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.N) {
            manager.areNotificationsEnabled()
        } else {
            true
        }
    }

    override fun onResume() {
        super.onResume()
        if (!cleanupUpdatePackageOnResume) return
        cleanupUpdatePackageOnResume = false
        cleanupUpdatePackage()
    }

    private fun cleanupUpdatePackage() {
        runCatching { File(cacheDir, updateDirectory).deleteRecursively() }
        // Remove packages left by ota_update versions used before the native installer.
        runCatching { File(filesDir, "ota_update").deleteRecursively() }
    }

    private fun installUpdatePackage(path: String?, result: MethodChannel.Result) {
        if (path.isNullOrBlank()) {
            result.error("invalid_path", "安装包路径为空", null)
            return
        }
        try {
            val root = File(cacheDir, updateDirectory).canonicalFile
            val apk = File(path).canonicalFile
            val rootPrefix = root.path + File.separator
            if (!apk.isFile ||
                !apk.path.startsWith(rootPrefix) ||
                !apk.name.endsWith(".apk", ignoreCase = true)
            ) {
                result.error("invalid_path", "安装包路径无效", null)
                return
            }

            val uri = FileProvider.getUriForFile(
                this,
                "$packageName.update_provider",
                apk
            )
            val intent = Intent(Intent.ACTION_INSTALL_PACKAGE).apply {
                setDataAndType(uri, "application/vnd.android.package-archive")
                addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
            }
            cleanupUpdatePackageOnResume = true
            startActivity(intent)
            result.success(null)
        } catch (error: Exception) {
            cleanupUpdatePackageOnResume = false
            result.error("installer_unavailable", error.message, null)
        }
    }

    private fun requestInstallPermission(result: MethodChannel.Result) {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.O ||
            packageManager.canRequestPackageInstalls()
        ) {
            result.success(true)
            return
        }
        if (installPermissionResult != null) {
            result.error("already_pending", "Install permission request is already open", null)
            return
        }
        installPermissionResult = result
        val intent = Intent(
            Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES,
            Uri.parse("package:$packageName")
        )
        try {
            startActivityForResult(intent, installPermissionRequestCode)
        } catch (error: Exception) {
            installPermissionResult = null
            result.error("settings_unavailable", error.message, null)
        }
    }

    @Deprecated("Deprecated in Java")
    override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {
        super.onActivityResult(requestCode, resultCode, data)
        if (requestCode != installPermissionRequestCode) return
        installPermissionResult?.success(
            Build.VERSION.SDK_INT < Build.VERSION_CODES.O ||
                packageManager.canRequestPackageInstalls()
        )
        installPermissionResult = null
    }

    private fun systemAccentColor(): Long? {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.S) return null
        return resources.getColor(android.R.color.system_accent1_500, theme)
            .toLong() and 0xffffffffL
    }

    private fun iconPng(pkg: String): ByteArray? {
        return try {
            drawableToPng(packageManager.getApplicationIcon(pkg))
        } catch (_: PackageManager.NameNotFoundException) {
            null
        } catch (_: Throwable) {
            null
        }
    }

    private fun appLabel(pkg: String): String? {
        return try {
            val info = packageManager.getApplicationInfo(pkg, 0)
            packageManager.getApplicationLabel(info).toString().ifEmpty { null }
        } catch (_: PackageManager.NameNotFoundException) {
            null
        } catch (_: Throwable) {
            null
        }
    }

    private fun drawableToPng(drawable: Drawable): ByteArray? {
        var ownsBitmap = false
        val bitmap = if (drawable is BitmapDrawable && drawable.bitmap != null) {
            val source = drawable.bitmap
            Bitmap.createScaledBitmap(source, iconSize, iconSize, true).also {
                ownsBitmap = it !== source
            }
        } else {
            ownsBitmap = true
            val bmp = Bitmap.createBitmap(iconSize, iconSize, Bitmap.Config.ARGB_8888)
            val canvas = Canvas(bmp)
            drawable.setBounds(0, 0, canvas.width, canvas.height)
            drawable.draw(canvas)
            bmp
        }
        return try {
            ByteArrayOutputStream().use { stream ->
                if (bitmap.compress(Bitmap.CompressFormat.PNG, 100, stream)) {
                    stream.toByteArray()
                } else {
                    null
                }
            }
        } finally {
            if (ownsBitmap) bitmap.recycle()
        }
    }
}
