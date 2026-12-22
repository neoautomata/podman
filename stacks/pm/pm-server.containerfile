FROM docker.io/library/golang:1.27-alpine AS go-builder
ARG BUILD_VERSION=""
WORKDIR /src

# Download Go modules first to maximize layer cache reuse.
COPY server/go.mod server/go.sum ./server/
RUN cd /src/server && go mod download
COPY desktop/go.mod desktop/go.sum ./desktop/
RUN cd /src/desktop && go mod download

COPY server ./server
COPY desktop ./desktop

RUN set -eu; \
    VER="${BUILD_VERSION:-$(date -u +%Y.%m.%d_%H%M)}"; \
    cd /src/server; \
    CGO_ENABLED=0 go build -trimpath \
      -ldflags="-s -w -X phone_mon/server/internal/version.Version=${VER}" \
      -o /out/phonemon-server ./cmd/phonemon-server; \
    cd /src/desktop; \
    for arch in amd64 arm64; do \
      target="linux-${arch}"; \
      mkdir -p "/out/updates/${target}"; \
      CGO_ENABLED=0 GOOS=linux GOARCH="${arch}" go build -trimpath \
        -ldflags="-s -w -X phone_mon/desktop/internal/version.Version=${VER}" \
        -o "/out/updates/${target}/phonemon-agentd" ./cmd/phonemon-agentd; \
      CGO_ENABLED=0 GOOS=linux GOARCH="${arch}" go build -trimpath \
        -ldflags="-s -w -X phone_mon/desktop/internal/version.Version=${VER}" \
        -o "/out/updates/${target}/phonemonctl" ./cmd/phonemonctl; \
      h_agent_line="$(sha256sum "/out/updates/${target}/phonemon-agentd")"; \
      h_agent="${h_agent_line%% *}"; \
      h_ctl_line="$(sha256sum "/out/updates/${target}/phonemonctl")"; \
      h_ctl="${h_ctl_line%% *}"; \
      printf '{"version":"%s","target":"%s","artifacts":[{"name":"phonemon-agentd","filename":"phonemon-agentd","sha256":"%s"},{"name":"phonemonctl","filename":"phonemonctl","sha256":"%s"}]}\n' \
        "${VER}" "${target}" "${h_agent}" "${h_ctl}" > "/out/updates/${target}/latest.json"; \
    done; \
    for arch in amd64 arm64; do \
      target="windows-${arch}"; \
      mkdir -p "/out/updates/${target}"; \
      CGO_ENABLED=0 GOOS=windows GOARCH="${arch}" go build -trimpath \
        -ldflags="-s -w -X phone_mon/desktop/internal/version.Version=${VER}" \
        -o "/out/updates/${target}/phonemon-winservice.exe" ./cmd/phonemon-winservice; \
      h_win_line="$(sha256sum "/out/updates/${target}/phonemon-winservice.exe")"; \
      h_win="${h_win_line%% *}"; \
      printf '{"version":"%s","target":"%s","artifacts":[{"name":"phonemon-winservice.exe","filename":"phonemon-winservice.exe","sha256":"%s"}]}\n' \
        "${VER}" "${target}" "${h_win}" > "/out/updates/${target}/latest.json"; \
    done

FROM docker.io/library/eclipse-temurin:17-jdk-jammy AS android-builder
ARG BUILD_VERSION=""
ENV ANDROID_HOME=/opt/android-sdk
ENV PATH="${ANDROID_HOME}/cmdline-tools/latest/bin:${ANDROID_HOME}/platform-tools:${PATH}"

RUN set -eu; \
    apt-get update && apt-get install -y --no-install-recommends curl unzip ca-certificates; \
    rm -rf /var/lib/apt/lists/*; \
    mkdir -p "${ANDROID_HOME}/cmdline-tools"; \
    curl -fsSL https://dl.google.com/android/repository/commandlinetools-linux-11076708_latest.zip -o /tmp/cmdline-tools.zip; \
    printf '2d2d50857e4eb553af5a6dc3ad507a17adf43d115264b1afc116f95c92e5e258  /tmp/cmdline-tools.zip\n' | sha256sum -c -; \
    unzip -q /tmp/cmdline-tools.zip -d "${ANDROID_HOME}/cmdline-tools"; \
    mv "${ANDROID_HOME}/cmdline-tools/cmdline-tools" "${ANDROID_HOME}/cmdline-tools/latest"; \
    rm -f /tmp/cmdline-tools.zip; \
    yes | sdkmanager --licenses >/dev/null || true; \
    sdkmanager "platforms;android-35" "build-tools;35.0.0"

WORKDIR /src/android
COPY android ./

RUN --mount=type=secret,id=android_keystore \
    --mount=type=secret,id=android_keystore_pass \
    --mount=type=secret,id=android_key_alias \
    --mount=type=secret,id=android_key_pass \
    set -eu; \
    VER="${BUILD_VERSION:-$(date -u +%Y.%m.%d_%H%M)}"; \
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
COPY --from=go-builder /out/phonemon-server /usr/local/bin/phonemon-server
COPY --from=go-builder /out/updates /opt/phonemon/updates
COPY --from=android-builder /out/updates/android /opt/phonemon/updates/android
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/phonemon-server"]
