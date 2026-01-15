#!/bin/bash
set -e

# 配置信息
REGISTRY="registry.cn-hangzhou.aliyuncs.com"
read -p "Enter Registry User: " USER
read -s -p "Enter Registry Password: " PASS
echo ""
NAMESPACE="johnroot"
PLATFORMS="linux/amd64,linux/arm64,linux/arm/v7"

# 1. 登录阿里云镜像仓库
echo "=== Logging into Registry ==="
echo "$PASS" | docker login "$REGISTRY" -u "$USER" --password-stdin

# 2. 创建并使用 buildx 构建器
echo "=== Setting up Buildx ==="
BUILDER_NAME="build-rustun"
if ! docker buildx inspect "$BUILDER_NAME" > /dev/null 2>&1; then
    docker buildx create --use --name "$BUILDER_NAME" --driver docker-container
else
    docker buildx use "$BUILDER_NAME"
fi


echo "=== Building and Pushing Image ==="
docker buildx build \
  --platform "$PLATFORMS" \
  -t "$REGISTRY/$NAMESPACE/m3u8proxy:latest" \
  -f Dockerfile \
  . \
  --push

# 5. 清理悬空镜像
echo "=== Cleaning up ==="
docker image prune -f

echo "=== All Done! ==="
