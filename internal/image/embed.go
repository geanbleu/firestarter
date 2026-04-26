package image

import _ "embed"

// agentBinary is the statically-compiled guest-agent binary, embedded at build
// time. Regenerate it with:
//
//	go generate ./internal/image/
//
//go:generate sh -c "CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags='-s -w' -o data/agent ../../cmd/guest-agent/"
//go:embed data/agent
var agentBinary []byte
