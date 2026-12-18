package relay

import "testing"

func TestValidateSeam(t *testing.T) {
	cfg, err := Validate("", "")
	if err != nil || cfg.Enabled || cfg.Provisioned {
		t.Fatalf("unset must disable cleanly: %+v %v", cfg, err)
	}
	cfg, err = Validate("https://relay.example.com/", "relay.example.com")
	if err != nil || !cfg.Enabled || cfg.Provisioned || cfg.API != "https://relay.example.com" {
		t.Fatalf("valid pair: %+v %v", cfg, err)
	}
	for _, pair := range [][2]string{
		{"https://relay.example.com", ""},
		{"", "relay.example.com"},
		{"http://relay.example.com", "relay.example.com"},
		{"https://user:pass@relay.example.com", "relay.example.com"},
		{"https://relay.example.com/?x=1", "relay.example.com"},
		{"https://relay.example.com", "relay"},
		{"https://relay.example.com", "*.example.com"},
		{"https://relay.example.com", "relay.example.com."},
		{"https://relay.example.com", "203.0.113.7"},
		{"https://relay.example.com", "-relay.example.com"},
	} {
		if _, err := Validate(pair[0], pair[1]); err == nil {
			t.Fatalf("accepted invalid pair %q %q", pair[0], pair[1])
		}
	}
}
