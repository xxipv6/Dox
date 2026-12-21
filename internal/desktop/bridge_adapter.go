package desktop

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

// agentTunnelAdapter exposes container tunnel operations to internal/forward.
type agentTunnelAdapter struct{ b *DoxBridge }

func (a agentTunnelAdapter) TunnelStatus(sessionID, container string) (bool, string) {
	st := a.b.ag.Status(sessionID, container, false)
	return st.Installed, st.Version
}

func (a agentTunnelAdapter) TunnelCall(sessionID, container, method string, params any) (json.RawMessage, error) {
	return a.b.ag.Call(sessionID, container, method, params)
}

func (a agentTunnelAdapter) SetTunnelHandler(sessionID, container string, cb func(ev map[string]any)) {
	a.b.ag.SetTunnelHandler(sessionID, container, cb)
}

func (a agentTunnelAdapter) AddTunnelIntent(sessionID, container, ruleID, listenAddr string) {
	a.b.ag.AddTunnelIntent(sessionID, container, ruleID, listenAddr)
}

func (a agentTunnelAdapter) RemoveTunnelIntent(sessionID, container, ruleID string) {
	a.b.ag.RemoveTunnelIntent(sessionID, container, ruleID)
}
