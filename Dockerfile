# rtelegram in a container. The image holds the program, the certificates it
# checks Telegram's against, and nothing else.
#
#   docker build -t rtelegram .
#
# compose.example.yaml shows how to run it next to rTorrent.
FROM golang:1.26.12-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=docker
RUN CGO_ENABLED=0 GOWORK=off go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/rtelegram . \
 && mkdir /out/state

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /out/rtelegram /rtelegram
# The state file: notifications, rules, and the like. A new volume takes this
# folder's owner. If the container runs as another user, make the volume
# writable to that one.
COPY --from=build --chown=1000:1000 /out/state /state
VOLUME /state
ENV RT_STATE=/state/state.json
USER 1000:1000
ENTRYPOINT ["/rtelegram"]
