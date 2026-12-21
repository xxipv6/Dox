package main

import (
	"encoding/json"
)

// agentSearchAdapter exposes the agent manager to the search package without
// creating a package import cycle.
type agentSearchAdapter struct{ b *DoxBridge }

func (a agentSearchAdapter) AgentStatus(sessionID, container string) (bool, string) {
	st := a.b.ag.Status(sessionID, container, false)
	return st.Installed, st.Version
}

func (a agentSearchAdapter) AgentCall(sessionID, container, method string, params any) (json.RawMessage, error) {
	return a.b.ag.Call(sessionID, container, method, params)
}
