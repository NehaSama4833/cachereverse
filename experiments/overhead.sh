#!/bin/sh
# What the proxy itself costs, against a backend that answers instantly, with
# nginx as the yardstick. Needs nginx and wrk. Prints wrk's output per case.
#
# backend on CPU 0, proxy on CPU 1, wrk on CPUs 2 and 3.
set -eu
cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'kill $(cat "$work"/*.pid 2>/dev/null) 2>/dev/null || true; [ -n "${router:-}" ] && kill $router 2>/dev/null; rm -rf "$work"' EXIT

nginx_conf() { # name, server block body, extra http lines
	cat > "$work/$1.conf" <<CONF
pid $work/$1.pid;
error_log $work/$1.err;
worker_processes 1;
events { worker_connections 1024; }
http {
  access_log off;
  client_body_temp_path $work/body-$1;
  proxy_temp_path $work/proxy-$1;
  keepalive_requests 1000000;
  $3
  server { $2 }
}
CONF
}
body='{"content":"ok","stop":true}'
nginx_conf backend "listen 127.0.0.1:18201; location / { return 200 '$body'; }" ""
nginx_conf proxy "listen 127.0.0.1:18202; location / { proxy_pass http://b; proxy_http_version 1.1; proxy_set_header Connection ''; }" \
	"upstream b { server 127.0.0.1:18201; keepalive 64; }"
taskset -c 0 nginx -c "$work/backend.conf"
taskset -c 1 nginx -c "$work/proxy.conf"
GOMAXPROCS=1 taskset -c 1 build/cachereverse -listen 127.0.0.1:18203 -backends 127.0.0.1:18201 2> "$work/router.err" &
router=$!
sleep 1

# A 1 KB completion request, so the proxy has a prompt to read and hash.
cat > "$work/post.lua" <<'LUA'
wrk.method = "POST"
wrk.headers["Content-Type"] = "application/json"
wrk.body = '{"prompt":"' .. string.rep("the same prompt ", 64) .. '","n_predict":16}'
LUA

for rep in 1 2 3; do
	for case in direct:18201 nginx:18202 cachereverse:18203; do
		echo "== rep $rep ${case%:*}"
		taskset -c 2,3 wrk -t2 -c32 -d10s --latency -s "$work/post.lua" "http://127.0.0.1:${case#*:}/completion" |
			grep -E 'Requests/sec|Latency |50%|99%|Non-2xx|Socket errors'
	done
done
