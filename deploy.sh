#!/bin/bash

# TinyWeb1 高效部署脚本
# 用法: ./deploy.sh [分支名]
# 示例: ./deploy.sh feature/html-pages

set -e

BRANCH=${1:-feature/html-pages}
PROJECT_DIR=~/tinyWeb1
SERVER_DIR="$PROJECT_DIR/server(数据库代码)"
PORT=8080

echo "========================================"
echo "  🚀 TinyWeb1 快速部署"
echo "========================================"
echo "分支: $BRANCH"

# 0. 加载私密配置（密钥不进 git）
# JWT_SECRET / REDIS_PASSWORD 这类敏感值放在服务器的 ~/.tinyweb1.env，
# 该文件不进版本库。set -a 让 source 进来的变量自动 export 给后面的 nohup 进程。
# 【面试点】之前这里没导出 JWT_SECRET，线上一直在用代码里的开发默认密钥
# "dev-secret-key-do-not-use-in-production"——密钥进了代码库等于公开。
ENV_FILE="$HOME/.tinyweb1.env"
if [ -f "$ENV_FILE" ]; then
    set -a
    # shellcheck disable=SC1090
    source "$ENV_FILE"
    set +a
    echo "✅ 已加载私密配置: $ENV_FILE"
else
    echo "⚠️  未找到 $ENV_FILE，JWT_SECRET 将使用开发默认值（生产环境必须配置！）"
fi

# 1. Git操作
cd "$PROJECT_DIR"
git fetch origin
git reset --hard "origin/$BRANCH"

# 2. 强制释放端口（关键）
fuser -k $PORT/tcp 2>/dev/null || true

# 3. 编译
cd "$SERVER_DIR"
go build -o server.exe main.go

# 4. 设置环境变量并启动
export STATIC_DIR="$PROJECT_DIR/fronted"
export DB_HOST=localhost
export DB_PORT=3306
export DB_USER=root
export DB_PASS=
export DB_NAME=tinyweb1
# Redis：服务器本地实例。要关闭 Redis 功能就设 REDIS_ADDR=""
export REDIS_ADDR="${REDIS_ADDR:-localhost:6379}"
# 单个 API 请求最长 5 秒；超时后 DB 查询通过 context 自动取消
export REQUEST_TIMEOUT="${REQUEST_TIMEOUT:-5s}"
nohup bash -c "./server.exe" > server.log 2>&1 &

# 5. 健康检查
sleep 2
if curl -s http://localhost:$PORT/api/health > /dev/null; then
    echo "========================================"
    echo "  ✅ 部署成功"
    echo "========================================"
    echo "服务正在运行 (PID: $(pgrep -f server.exe))"
    echo "访问: http://1.15.224.88:$PORT"
    echo ""
else 
    echo "❌ 服务启动失败，查看日志:"
    tail -20 server.log
    exit 1
fi
