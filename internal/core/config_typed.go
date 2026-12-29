package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// DecodeSection liest einen verschachtelten Konfigurationsabschnitt thread-sicher
// über cfg.Get(path...) und dekodiert ihn per JSON-Roundtrip auf ein vorinitialisiertes
// Ziel *dst. Fehlt der Pfad oder ist der Wert nil, bleibt *dst unverändert (false, nil).
// Schlägt die Dekodierung fehl, bleibt *dst ebenfalls unverändert (true, err).
func DecodeSection[T any](cfg *Config, dst *T, path ...string) (bool, error) {
	if dst == nil {
		return false, errors.New("decode target must not be nil")
	}
	if cfg == nil || len(path) == 0 {
		return false, nil
	}
	raw, ok := cfg.Get(path...)
	if !ok || raw == nil {
		return false, nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return true, fmt.Errorf("config %s marshal: %w", strings.Join(path, "."), err)
	}
	tmp := *dst
	if err := json.Unmarshal(encoded, &tmp); err != nil {
		return true, fmt.Errorf("config %s decode: %w", strings.Join(path, "."), err)
	}
	*dst = tmp
	return true, nil
}
