package policy

import "testing"

func TestRoleMode(t *testing.T) {
	for _, mode := range []string{"", "persistent", "on_demand"} {
		demand, err := (Role{Mode: mode}).OnDemand()
		if err != nil || demand != (mode == "on_demand") {
			t.Fatalf("mode %q: %v %v", mode, demand, err)
		}
	}
	if _, err := (Role{Mode: "other"}).OnDemand(); err == nil {
		t.Fatal("invalid mode accepted")
	}
}

func TestRoleToolProfile(t *testing.T) {
	for _, profile := range []string{"", "worker", "orchestrator"} {
		if err := (Role{ToolProfile: profile}).ValidateToolProfile(); err != nil {
			t.Fatal(err)
		}
	}
	if err := (Role{ToolProfile: "other"}).ValidateToolProfile(); err == nil {
		t.Fatal("unknown tool profile accepted")
	}
}
