#!/usr/bin/env bash
set -u
echo '=== resolv ==='
cat /etc/resolv.conf
echo '=== TCP 443 to github IP ==='
timeout 5 bash -c 'echo >/dev/tcp/20.205.243.166/443' && echo tcp443=OK || echo tcp443=FAIL
echo '=== curl by IP ==='
curl -sS -m 10 -o /dev/null -w 'github_ip=%{http_code}\n' --resolve github.com:443:20.205.243.166 https://github.com/ || echo github_ip_fail
echo '=== curl baidu ==='
curl -sS -m 10 -o /dev/null -w 'baidu=%{http_code}\n' https://www.baidu.com/ || echo baidu_fail
echo '=== via clash if set ==='
echo "http_proxy=${http_proxy:-} https_proxy=${https_proxy:-}"
if [[ -n "${https_proxy:-}${HTTPS_PROXY:-}" ]]; then
  curl -sS -m 15 -o /dev/null -w 'github_proxy=%{http_code}\n' https://github.com/ || echo github_proxy_fail
fi
