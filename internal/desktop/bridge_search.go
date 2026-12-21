package desktop

import (
	"encoding/json"
	"fmt"

	"github.com/xxipv6/Dox/internal/search"
)

func (b *DoxBridge) searchStart(args []json.RawMessage) (string, error) {
	raw, err := argRequired(args, 0)
	if err != nil {
		return "", err
	}
	var params search.StartParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return "", fmt.Errorf("搜索参数无效: %w", err)
	}
	runID, engine, err := b.se.Start(params)
	if err != nil {
		return "", err
	}
	return jsonString(map[string]any{"runId": runID, "engine": engine})
}

func (b *DoxBridge) searchCancel(args []json.RawMessage) (string, error) {
	runID, _ := argString(args, 0)
	if runID != "" {
		b.se.Cancel(runID)
	}
	return "null", nil
}
