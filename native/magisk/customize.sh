# Magisk 模块安装脚本
ui_print "- 安装 UController Web 面板"
ui_print "- 面板地址: http://127.0.0.1:8099"
set_perm_recursive "$MODPATH/bin" 0 0 0755 0755
mkdir -p /data/adb/ucontroller-web
