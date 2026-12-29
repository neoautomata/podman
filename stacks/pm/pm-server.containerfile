FROM docker.io/library/golang:1.27-alpine AS server-builder
WORKDIR /src/server

COPY server/go.mod server/go.sum ./
RUN go mod download

COPY server ./
ARG SERVER_VERSION=""
RUN set -eu; \
    VER="${SERVER_VERSION:-$(date -u +%Y.%m.%d_%H%M)}"; \
    CGO_ENABLED=0 go build -trimpath \
      -ldflags="-s -w -X phone_mon/server/internal/version.Version=${VER}" \
      -o /out/phonemon-server ./cmd/phonemon-server

FROM docker.io/library/golang:1.27-alpine AS desktop-deps
WORKDIR /src/desktop
COPY desktop/go.mod desktop/go.sum ./
RUN go mod download

FROM desktop-deps AS linux-builder
WORKDIR /src
COPY desktop/cmd/phonemon-agentd ./desktop/cmd/phonemon-agentd
COPY desktop/cmd/phonemonctl ./desktop/cmd/phonemonctl
COPY desktop/internal/clock ./desktop/internal/clock
COPY desktop/internal/config ./desktop/internal/config
COPY desktop/internal/crypto ./desktop/internal/crypto
COPY desktop/internal/localui ./desktop/internal/localui
COPY desktop/internal/runner ./desktop/internal/runner
COPY desktop/internal/store ./desktop/internal/store
COPY desktop/internal/syncclient ./desktop/internal/syncclient
COPY desktop/internal/tracker ./desktop/internal/tracker
COPY desktop/internal/updater ./desktop/internal/updater
COPY desktop/internal/version ./desktop/internal/version
COPY desktop/internal/wire ./desktop/internal/wire
COPY desktop/internal/linux ./desktop/internal/linux
COPY install-linux.sh ./install-linux.sh
ARG LINUX_VERSION=""
RUN set -eu; \
    VER="${LINUX_VERSION:-$(date -u +%Y.%m.%d_%H%M)}"; \
    for arch in amd64 arm64; do \
      target="linux-${arch}"; \
      mkdir -p "/out/updates/${target}"; \
      CGO_ENABLED=0 GOOS=linux GOARCH="${arch}" go build -C /src/desktop -trimpath \
        -ldflags="-s -w -X phone_mon/desktop/internal/version.Version=${VER}" \
        -o "/out/updates/${target}/phonemon-agentd" ./cmd/phonemon-agentd; \
      CGO_ENABLED=0 GOOS=linux GOARCH="${arch}" go build -C /src/desktop -trimpath \
        -ldflags="-s -w -X phone_mon/desktop/internal/version.Version=${VER}" \
        -o "/out/updates/${target}/phonemonctl" ./cmd/phonemonctl; \
      stage="/tmp/stage-${target}"; \
      rm -rf "${stage}"; \
      mkdir -p "${stage}"; \
      cp "/out/updates/${target}/phonemon-agentd" "/out/updates/${target}/phonemonctl" /src/install-linux.sh "${stage}/"; \
      chmod 0755 "${stage}/phonemon-agentd" "${stage}/phonemonctl" "${stage}/install-linux.sh"; \
      bundle="phonemon-${target}-${VER}.tar.gz"; \
      tar -czf "/out/updates/${target}/${bundle}" -C "${stage}" phonemon-agentd phonemonctl install-linux.sh; \
      rm -rf "${stage}"; \
      h_agent_line="$(sha256sum "/out/updates/${target}/phonemon-agentd")"; \
      h_agent="${h_agent_line%% *}"; \
      h_ctl_line="$(sha256sum "/out/updates/${target}/phonemonctl")"; \
      h_ctl="${h_ctl_line%% *}"; \
      h_bundle_line="$(sha256sum "/out/updates/${target}/${bundle}")"; \
      h_bundle="${h_bundle_line%% *}"; \
      printf '{"version":"%s","target":"%s","artifacts":[{"name":"phonemon-agentd","filename":"phonemon-agentd","sha256":"%s"},{"name":"phonemonctl","filename":"phonemonctl","sha256":"%s"}],"bundle":{"filename":"%s","sha256":"%s"}}\n' \
        "${VER}" "${target}" "${h_agent}" "${h_ctl}" "${bundle}" "${h_bundle}" > "/out/updates/${target}/latest.json"; \
    done

FROM desktop-deps AS windows-builder
RUN apk add --no-cache zip
WORKDIR /src
COPY desktop/cmd/phonemon-winservice ./desktop/cmd/phonemon-winservice
COPY desktop/internal/clock ./desktop/internal/clock
COPY desktop/internal/config ./desktop/internal/config
COPY desktop/internal/crypto ./desktop/internal/crypto
COPY desktop/internal/localui ./desktop/internal/localui
COPY desktop/internal/runner ./desktop/internal/runner
COPY desktop/internal/store ./desktop/internal/store
COPY desktop/internal/syncclient ./desktop/internal/syncclient
COPY desktop/internal/tracker ./desktop/internal/tracker
COPY desktop/internal/updater ./desktop/internal/updater
COPY desktop/internal/version ./desktop/internal/version
COPY desktop/internal/wire ./desktop/internal/wire
COPY desktop/internal/win ./desktop/internal/win
COPY windows/install-windows.ps1 ./windows/install-windows.ps1
ARG WINDOWS_VERSION=""
RUN set -eu; \
    VER="${WINDOWS_VERSION:-$(date -u +%Y.%m.%d_%H%M)}"; \
    for arch in amd64 arm64; do \
      target="windows-${arch}"; \
      mkdir -p "/out/updates/${target}"; \
      CGO_ENABLED=0 GOOS=windows GOARCH="${arch}" go build -C /src/desktop -trimpath \
        -ldflags="-s -w -X phone_mon/desktop/internal/version.Version=${VER}" \
        -o "/out/updates/${target}/phonemon-winservice.exe" ./cmd/phonemon-winservice; \
      stage="/tmp/stage-${target}"; \
      rm -rf "${stage}"; \
      mkdir -p "${stage}"; \
      cp "/out/updates/${target}/phonemon-winservice.exe" /src/windows/install-windows.ps1 "${stage}/"; \
      bundle="phonemon-${target}-${VER}.zip"; \
      zip -j -q "/out/updates/${target}/${bundle}" "${stage}/phonemon-winservice.exe" "${stage}/install-windows.ps1"; \
      rm -rf "${stage}"; \
      h_win_line="$(sha256sum "/out/updates/${target}/phonemon-winservice.exe")"; \
      h_win="${h_win_line%% *}"; \
      h_bundle_line="$(sha256sum "/out/updates/${target}/${bundle}")"; \
      h_bundle="${h_bundle_line%% *}"; \
      printf '{"version":"%s","target":"%s","artifacts":[{"name":"phonemon-winservice.exe","filename":"phonemon-winservice.exe","sha256":"%s"}],"bundle":{"filename":"%s","sha256":"%s"}}\n' \
        "${VER}" "${target}" "${h_win}" "${bundle}" "${h_bundle}" > "/out/updates/${target}/latest.json"; \
    done

FROM docker.io/library/eclipse-temurin:17-jdk-jammy AS android-builder
ENV ANDROID_HOME=/opt/android-sdk
ENV PATH="${ANDROID_HOME}/cmdline-tools/latest/bin:${ANDROID_HOME}/platform-tools:${PATH}"

RUN set -eu; \
    apt-get update && apt-get install -y --no-install-recommends curl unzip ca-certificates; \
    rm -rf /var/lib/apt/lists/*; \
    mkdir -p "${ANDROID_HOME}/cmdline-tools"; \
    curl -fsSL https://dl.google.com/android/repository/commandlinetools-linux-11076708_latest.zip -o /tmp/cmdline-tools.zip; \
    printf '2d2d50857e4eb553af5a6dc3ad507a17adf43d115264b1afc116f95c92e5e258  /tmp/cmdline-tools.zip\n' > /tmp/cmdline-tools.sha256; \
    sha256sum -c /tmp/cmdline-tools.sha256; \
    rm -f /tmp/cmdline-tools.sha256; \
    unzip -q /tmp/cmdline-tools.zip -d "${ANDROID_HOME}/cmdline-tools"; \
    mv "${ANDROID_HOME}/cmdline-tools/cmdline-tools" "${ANDROID_HOME}/cmdline-tools/latest"; \
    rm -f /tmp/cmdline-tools.zip; \
    i=0; while [ "$i" -lt 50 ]; do printf 'y\n'; i=$((i + 1)); done > /tmp/yes.txt; \
    sdkmanager --licenses < /tmp/yes.txt >/dev/null; \
    rm -f /tmp/yes.txt; \
    sdkmanager "platforms;android-35" "build-tools;35.0.0"

WORKDIR /src/android
COPY android ./

ARG ANDROID_VERSION=""
RUN --mount=type=secret,id=android_keystore \
    --mount=type=secret,id=android_keystore_pass \
    --mount=type=secret,id=android_key_alias \
    --mount=type=secret,id=android_key_pass \
    set -eu; \
    VER="${ANDROID_VERSION:-$(date -u +%Y.%m.%d_%H%M)}"; \
    export PHONEMON_VERSION="${VER}"; \
    export PHONEMON_KEYSTORE_FILE="/run/secrets/android_keystore"; \
    PHONEMON_KEYSTORE_PASSWORD="$(tr -d '\r\n' < /run/secrets/android_keystore_pass)"; \
    export PHONEMON_KEYSTORE_PASSWORD; \
    PHONEMON_KEY_ALIAS="$(tr -d '\r\n' < /run/secrets/android_key_alias)"; \
    export PHONEMON_KEY_ALIAS; \
    PHONEMON_KEY_PASSWORD="$(tr -d '\r\n' < /run/secrets/android_key_pass)"; \
    export PHONEMON_KEY_PASSWORD; \
    chmod +x ./gradlew; \
    ./gradlew assembleRelease --no-daemon; \
    mkdir -p /out/updates/android; \
    APK_NAME="phonemon-${VER}.apk"; \
    cp app/build/outputs/apk/release/app-release.apk "/out/updates/android/${APK_NAME}"; \
    APK_SHA_LINE="$(sha256sum "/out/updates/android/${APK_NAME}")"; \
    APK_SHA="${APK_SHA_LINE%% *}"; \
    printf '{"version":"%s","filename":"%s","sha256":"%s"}\n' \
      "${VER}" "${APK_NAME}" "${APK_SHA}" > /out/updates/android/latest.json

FROM docker.io/library/alpine:3.25
RUN apk add --no-cache ca-certificates \
    && addgroup -g 10001 -S app \
    && adduser -u 10001 -S -G app -h /data -D app \
    && mkdir -p /data \
    && chown 10001:10001 /data
COPY --from=server-builder /out/phonemon-server /usr/local/bin/phonemon-server
COPY --from=linux-builder /out/updates /opt/phonemon/updates
COPY --from=windows-builder /out/updates /opt/phonemon/updates
COPY --from=android-builder /out/updates/android /opt/phonemon/updates/android
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/phonemon-server"]
