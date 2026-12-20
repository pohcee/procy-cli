module github.com/pohcee/procy-cli/drive

go 1.26.0

require (
	bazil.org/fuse v0.0.0-20230120002735-62a210ff1fd5
	github.com/gorilla/websocket v1.5.3
	github.com/pohcee/procy-server/share/session v0.0.0
	github.com/pohcee/procy-server/share/switches v0.0.0
	github.com/stretchr/testify v1.12.1
	github.com/winfsp/cgofuse v1.6.1-0.20260531120352-2fa812d1bdc7
	golang.org/x/sys v0.51.0
	golang.org/x/term v0.47.0
)

require (
	github.com/pelletier/go-toml/v2 v2.4.3 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
)

replace github.com/pohcee/procy-server/share/session => /home/jason/code/procy/.claude/worktrees/auth/server-a/share/session

replace github.com/pohcee/procy-server/share/switches => /home/jason/code/procy/.claude/worktrees/auth/server-p/share/switches
