module github.com/pohcee/procy-cli/drive

go 1.26.0

require (
	bazil.org/fuse v0.0.0-20230120002735-62a210ff1fd5
	github.com/gorilla/websocket v1.5.3
	github.com/pohcee/procy-server/share/session v0.2.1-0.20261231112416-32409402aff2
	github.com/stretchr/testify v1.12.1
	github.com/winfsp/cgofuse v1.6.1-0.20260531120352-2fa812d1bdc7
	golang.org/x/crypto v0.58.0
	golang.org/x/sys v0.51.0
	golang.org/x/term v0.47.0
)

require (
	github.com/google/uuid v1.6.0 // indirect
	github.com/pelletier/go-toml/v2 v2.4.3 // indirect
	github.com/pion/datachannel v1.6.4 // indirect
	github.com/pion/dtls/v3 v3.1.16 // indirect
	github.com/pion/ice/v4 v4.4.11 // indirect
	github.com/pion/interceptor v0.1.53 // indirect
	github.com/pion/logging v0.2.4 // indirect
	github.com/pion/mdns/v2 v2.2.2 // indirect
	github.com/pion/randutil v0.1.0 // indirect
	github.com/pion/rtcp v1.2.21 // indirect
	github.com/pion/rtp v1.10.6 // indirect
	github.com/pion/sctp v1.12.4 // indirect
	github.com/pion/sdp/v3 v3.0.20 // indirect
	github.com/pion/srtp/v3 v3.1.3 // indirect
	github.com/pion/stun/v4 v4.0.1 // indirect
	github.com/pion/transport/v5 v5.1.7 // indirect
	github.com/pion/turn/v5 v5.1.5 // indirect
	github.com/pion/webrtc/v4 v4.2.32 // indirect
	github.com/wlynxg/anet v0.0.5 // indirect
	golang.org/x/net v0.60.0 // indirect
	golang.org/x/time v0.14.0 // indirect
)

require (
	github.com/pohcee/procy-server/share/switches v0.2.0
	go.yaml.in/yaml/v3 v3.0.5 // indirect
)

require (
	github.com/pohcee/procy-server/share/direct v0.0.0-20261231112416-32409402aff2
	github.com/pohcee/procy-server/share/storage v0.1.0
)

replace github.com/pion/sctp => github.com/pohcee/procy-server/third_party/sctp v0.0.0-20261231112416-32409402aff2
