#!/usr/bin/env bash
# Linux CI: exercise the GitHub bootstrap with local fixtures and no real services or downloads.
set -euo pipefail
testroot=$(mktemp -d)
export testroot
trap 'rm -rf -- "$testroot"' EXIT
cp deploy/get-agent.sh "$testroot/"
cd "$testroot"
mkdir bin
export PATH="$testroot/bin:$PATH"
cat > bin/uname <<'SH'
#!/bin/bash
if [[ $1 == -s ]]; then echo Linux; else echo x86_64; fi
SH
cat > bin/curl <<'SH'
#!/bin/bash
set -eu
[[ $4 == https://github.com/ACnoway/duobei/releases/* && $5 == -o ]]
cp "$testroot/$6" "$6"
SH
cat > bin/docker <<'SH'
#!/bin/bash
set -eu
case $1 in
  container) exit 1;;
  pull) [[ $2 == ghcr.io/acnoway/duobei-agent:latest ]];;
  run)
    [[ $* == *DUOBEI_SERVER_URL=https://panel.example.org* && $* == *duobei-agent-data:/var/lib/duobei/agent* ]]
    [[ $* != *mock-code* ]]
    if [[ $* == *--enroll-stdin* ]]; then
      read -r code; [[ $code == mock-code ]]; touch "$testroot/enrolled"
    else
      [[ -e $testroot/enrolled && $* == *'--restart unless-stopped'* ]]; touch "$testroot/started"
    fi;;
  *) exit 1;;
esac
SH
printf '#!/bin/bash\nexec "$@"\n' > bin/sudo
chmod +x bin/*
for version in 1.2.3 1.2.4-rc.1; do
  pkg="duobei-agent_${version}_linux_amd64"
  mkdir "$pkg"
  cat > "$pkg/install-agent.sh" <<'SH'
test "$1" = https://panel.example.org && basename "$PWD" > "$testroot/installed"
SH
  tar -czf "$pkg.tar.gz" "$pkg"
done
sha256sum ./*.tar.gz | sed 's|  \./|  |' > SHA256SUMS.txt
for version in 1.2.3 1.2.4-rc.1; do
  tag=$version
  if [[ $tag == 1.2.3 ]]; then tag=latest; fi
  script -qec "bash get-agent.sh auto https://panel.example.org $tag" /dev/null </dev/null
  [[ $(cat installed) == "duobei-agent_${version}_linux_amd64" ]]
done
rm installed
echo corrupt >> duobei-agent_1.2.3_linux_amd64.tar.gz
if script -qec 'bash get-agent.sh linux https://panel.example.org' /dev/null </dev/null >/dev/null; then exit 1; fi
[[ ! -e installed ]]
for url in 'http://panel.example.org' 'https://127.0.0.1' 'https://name@domain' 'https://domain:65536' 'https://domain/path'; do
  if bash get-agent.sh docker "$url" 2>/dev/null; then exit 1; fi
done
# Feed the script on stdin and the prompts on a separate pseudo-terminal, like curl | bash.
printf 'mock-code\n' | script -qec 'cat get-agent.sh | bash -s -- docker https://panel.example.org' /dev/null >/dev/null
[[ -f started ]]
rm started enrolled
printf 'docker\nhttps://panel.example.org\nmock-code\n' | script -qec 'cat get-agent.sh | bash' /dev/null >/dev/null
[[ -f started ]]
rm started enrolled
sed '$d' get-agent.sh | bash -s -- docker https://panel.example.org
[[ ! -e started && ! -e enrolled ]]
echo 'Agent bootstrap: release selection, checksum failures and Docker enrollment passed'
