#!/system/bin/sh
# Magisk 管理器中手动点"运行"可重启面板
pkill -f ucontroller-web 2>/dev/null
MODDIR=${0%/*}
nohup "$MODDIR/service.sh" >/dev/null 2>&1 &
echo "ucontroller-web 已重启，访问 http://127.0.0.1:8099"
