package desktop

import (
	"encoding/json"
	"fmt"

	"github.com/xxipv6/Dox/internal/forward"
)

func (b *DoxBridge) addForward(args []json.RawMessage) (string, error) {
	raw, err := argRequired(args, 0)
	if err != nil {
		return "", err
	}
	var in forward.Input
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("转发规则参数无效: %w", err)
	}
	rule, err := b.fw.Add(in)
	if err != nil {
		return "", err
	}
	return jsonString(rule)
}
