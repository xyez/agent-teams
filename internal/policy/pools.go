package policy

import "fmt"

// Pool identifiers are case-sensitive ASCII names; duplicates retain first order.
func ValidatePool(name string) error {
	if name == "" {
		return fmt.Errorf("pool name must not be empty")
	}
	for i, c := range []byte(name) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || i > 0 && (c == '_' || c == '-') {
			continue
		}
		return fmt.Errorf("invalid pool name %q", name)
	}
	return nil
}
func NormalizePools(input []string) ([]string, error) {
	var out []string
	if input != nil {
		out = make([]string, 0, len(input))
	}
	seen := map[string]bool{}
	for _, name := range input {
		if err := ValidatePool(name); err != nil {
			return nil, err
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out, nil
}
