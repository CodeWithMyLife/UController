#!/bin/sh
# 交叉编译各平台二进制并打包 Magisk 模块。
# 用法: ./native/build.sh   （需要本机有 go，或在 GitHub Actions 中运行）
set -e
cd "$(dirname "$0")/server"

build() {
  echo "==> $1/$2"
  CGO_ENABLED=0 GOOS=$1 GOARCH=$2 go build -ldflags "-s -w" -o "../dist/ucontroller-web-$1-$2" .
}

build android arm64
# android/amd64 需要 cgo，跳过（真机几乎都是 arm64）
build linux arm64
build linux amd64

# Magisk 模块 zip
cd ..
rm -rf magisk/bin
mkdir -p magisk/bin
cp dist/ucontroller-web-android-arm64 magisk/bin/ucontroller-web
chmod 755 magisk/bin/ucontroller-web
(cd magisk && zip -r -9 ../dist/ucontroller-web-magisk.zip . -x 'bin/.gitkeep')
echo "==> dist/"
ls -la dist/
