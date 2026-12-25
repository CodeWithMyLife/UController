#!/system/bin/sh
# 开机后启动 Web 面板。后端地址按你的核心配置修改：
MODDIR=${0%/*}
DATA=/data/adb/ucontroller-web
mkdir -p "$DATA"
export UCONTROLLER_BACKEND="http://127.0.0.1:9090"
export UCONTROLLER_SECRET=""
export UCONTROLLER_LISTEN="127.0.0.1:8099"
export UCONTROLLER_DATA="$DATA"
# 等待核心就绪
sleep 10
exec "$MODDIR/bin/ucontroller-web" >>"$DATA/server.log" 2>&1
