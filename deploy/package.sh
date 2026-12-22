#!/usr/bin/env bash
# Build the unified distribution and the smaller outbound-only Agent separately.
set -euo pipefail
: "${GOOS:?}" "${GOARCH:?}" "${VERSION:?}" "${COMMIT:?}" "${BUILD_TIME:?}"
export CGO_ENABLED=0
test -s web/dist/index.html
module=github.com/ACnoway/duobei/internal/version
mkdir -p release-assets
for name in duobei duobei-agent; do
  package="${name}_${VERSION}_${GOOS}_${GOARCH}"
  stage="dist/$package"
  mkdir -p dist
  mkdir "$stage"
  binary=$name
  if [[ $GOOS == windows ]]; then binary+=.exe; fi
  go build -trimpath -ldflags "-s -w -X $module.Version=$VERSION -X $module.Commit=$COMMIT -X $module.BuildTime=$BUILD_TIME" \
    -o "$stage/$binary" "./cmd/$name"
  cp LICENSE README.md docs/RECOVERY_GUIDE.md docs/AGENT_INSTALL.md "$stage/"
  if [[ $name == duobei ]]; then
    mkdir "$stage/deploy"
    case "$GOOS" in
      linux)
        install -m 0755 deploy/install.sh "$stage/deploy/"
        cp -r deploy/systemd "$stage/deploy/" ;;
      darwin) cp deploy/macos/com.duobei.agent.plist "$stage/deploy/" ;;
      windows) cp deploy/windows/install-agent.ps1 "$stage/deploy/" ;;
    esac
    if [[ $GOOS/$GOARCH == linux/amd64 ]]; then "$stage/$binary" version; fi
  else
    case "$GOOS" in
      linux)
        install -m 0755 deploy/install-agent.sh "$stage/"
        cp deploy/duobei-agent.service "$stage/"
        bash "$stage/install-agent.sh" check ;;
      darwin) sed 's|/usr/local/bin/duobei\b|/usr/local/bin/duobei-agent|g' deploy/macos/com.duobei.agent.plist > "$stage/com.duobei.agent.plist" ;;
      windows)
        sed 's/duobei\.exe/duobei-agent.exe/g' deploy/windows/install-agent.ps1 > "$stage/install-agent.ps1"
        makensis -V2 -NOCD -DARCH="$GOARCH" -DVERSION="$VERSION" deploy/windows/agent-setup.nsi
        test -s "release-assets/duobei-agent-setup-windows-$GOARCH.exe" ;;
    esac
    if [[ $GOOS/$GOARCH == linux/amd64 ]]; then
      state=$(mktemp -d)
      "$stage/$binary" --probe --state-dir "$state" >/dev/null
      rm -r -- "$state"
    fi
  fi
  if [[ $GOOS == windows ]]; then
    (cd dist && zip -rq "../release-assets/$package.zip" "$package")
  else
    tar -C dist -czf "release-assets/$package.tar.gz" "$package"
  fi
done
