package main

import _ "embed"

// The bundled dox-agent binaries are embedded into the Go desktop binary so
// opt-in "remote assistant" installation works without external resources.

//go:embed build/agent/dox-agent-linux-amd64
var agentLinuxAMD64 []byte

//go:embed build/agent/dox-agent-linux-arm64
var agentLinuxARM64 []byte

//go:embed build/agent/version.txt
var bundledAgentVersionRaw string
