package desktop

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"path"
	"time"

	"github.com/google/uuid"
)

func contextWithTimeout(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

func uuidString() string { return uuid.NewString() }

func pathJoin(elem ...string) string { return path.Join(elem...) }

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return b
}

func encodeBase64(data []byte) string {
	return base64.StdEncoding.EncodeToString(data)
}

func decodeBase64Tolerant(s string) ([]byte, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

// noopResult discards a container fs call payload and returns JSON null.
func noopResult(raw json.RawMessage, err error) (string, error) {
	if err != nil {
		return "", err
	}
	return "null", nil
}
