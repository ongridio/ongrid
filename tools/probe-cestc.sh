echo === hosts ===
getent hosts code.cestc.cn || true
echo === tcp 22 fake/dns ===
timeout 4 bash -c "echo >/dev/tcp/code.cestc.cn/22" && echo dns22=OK || echo dns22=FAIL
echo === tcp 22 corp IP ===
timeout 4 bash -c "echo >/dev/tcp/10.32.43.2/22" && echo ip22=OK || echo ip22=FAIL
echo === tcp 22 fakeip ===
timeout 4 bash -c "echo >/dev/tcp/198.19.0.4/22" && echo fake22=OK || echo fake22=FAIL
echo === git ===
GIT_TERMINAL_PROMPT=0 timeout 15 git ls-remote git@code.cestc.cn:ccos/cnm/cmdb.git 2>&1 | head -20
