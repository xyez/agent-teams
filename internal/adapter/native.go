package adapter

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// DerivedID creates a correlation key from native scope coordinates. Callers
// use it only when a repeat can be distinguished from a distinct callback.
func DerivedID(fields ...any) string {
	data, _ := json.Marshal(fields)
	sum := sha256.Sum256(data)
	return "derived:" + hex.EncodeToString(sum[:])
}

func ManagedJSON(config any) []byte {
	out, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		panic(err)
	} // Configurations contain only statically serializable values.
	return append(out, '\n')
}

func Capabilities(version, evidence string, supported, observed, unverified []string) []Capability {
	result := make([]Capability, 0, len(supported)+len(observed)+len(unverified))
	for _, name := range supported {
		result = append(result, Capability{Name: name, Status: "supported", Version: version, Evidence: evidence, VerifiedAt: "2026-12-07"})
	}
	for _, name := range observed {
		result = append(result, Capability{Name: name, Status: "observed", Version: version, Evidence: evidence,
			VerifiedAt: "2026-12-07", Fallback: "native terminal"})
	}
	for _, name := range unverified {
		result = append(result, Capability{Name: name, Status: "unverified", Version: version, Evidence: evidence, Fallback: "native terminal"})
	}
	return result
}
