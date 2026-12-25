import 'dart:io';

import 'package:flutter/foundation.dart';
import 'package:flutter/services.dart';

/// Android background keep-alive bridge.
///
/// All methods are no-ops (or return safe defaults) off Android so callers
/// do not need platform guards beyond hiding the UI entry itself.
class KeepAlive {
  KeepAlive._();

  static const _channel = MethodChannel('com.universal.controller/keep_alive');

  static bool get _supported => !kIsWeb && Platform.isAndroid;

  /// Start or stop the foreground keep-alive service. The native side also
  /// persists the flag in SharedPreferences, so the service comes back after
  /// process death / task removal without Dart involvement.
  static Future<void> setEnabled(bool enabled) async {
    if (!_supported) return;
    try {
      await _channel.invokeMethod<void>('setEnabled', {'enabled': enabled});
    } on PlatformException {
      // Service start can fail if the app is in background or notification
      // permission is missing; surface via [isEnabled] polling instead.
    }
  }

  static Future<bool> isEnabled() async {
    if (!_supported) return false;
    try {
      return await _channel.invokeMethod<bool>('isEnabled') ?? false;
    } on PlatformException {
      return false;
    }
  }

  static Future<bool> isIgnoringBatteryOptimizations() async {
    if (!_supported) return false;
    try {
      return await _channel.invokeMethod<bool>(
            'isIgnoringBatteryOptimizations',
          ) ??
          false;
    } on PlatformException {
      return false;
    }
  }

  /// Opens the system dialog asking the user to exempt the app from battery
  /// optimizations. Returns false when even the fallback page failed.
  static Future<bool> requestIgnoreBatteryOptimizations() async {
    if (!_supported) return false;
    try {
      return await _channel.invokeMethod<bool>(
            'requestIgnoreBatteryOptimizations',
          ) ??
          false;
    } on PlatformException {
      return false;
    }
  }

  /// Best-effort jump to the OEM auto-start page (ColorOS / MIUI / HarmonyOS
  /// / OriginOS ...), falling back to the app details page.
  static Future<bool> openAutoStartSettings() async {
    if (!_supported) return false;
    try {
      return await _channel.invokeMethod<bool>('openAutoStartSettings') ??
          false;
    } on PlatformException {
      return false;
    }
  }

  static Future<void> openNotificationSettings() async {
    if (!_supported) return;
    try {
      await _channel.invokeMethod<void>('openNotificationSettings');
    } on PlatformException {
      // Ignore.
    }
  }

  static Future<bool> areNotificationsEnabled() async {
    if (!_supported) return true;
    try {
      return await _channel.invokeMethod<bool>('areNotificationsEnabled') ??
          true;
    } on PlatformException {
      return true;
    }
  }
}
