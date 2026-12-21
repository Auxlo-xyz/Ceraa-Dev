package config

import (
	"reflect"
	"testing"
)

// A profile is the provider, whole: every field survives the
// conversion, including the reasoning vocabulary and service tier the
// hand copies dropped, and a selected profile serves exactly as
// stored, inheriting nothing from the base block. The fixture is
// built by reflection so a field added later is covered without
// updating this test.
func TestProfileServesExactlyAsStored(t *testing.T) {
	profile := ProviderProfile{}
	value := reflect.ValueOf(&profile).Elem()
	for i := 0; i < value.NumField(); i++ {
		field := value.Field(i)
		switch field.Kind() {
		case reflect.String:
			field.SetString("value-" + value.Type().Field(i).Name)
		case reflect.Int:
			field.SetInt(4242)
		case reflect.Bool:
			field.SetBool(true)
		case reflect.Slice:
			field.Set(reflect.ValueOf([]string{"low", "high"}))
		default:
			t.Fatalf("field %s has kind %s; extend the fixture", value.Type().Field(i).Name, field.Kind())
		}
	}
	cfg := DefaultConfig()
	cfg.LLM = LLMProvider{URL: "https://base.example", Model: "base/model", ServiceTier: "flex"}
	cfg.ActiveProvider = "work"
	cfg.ProviderProfiles = map[string]ProviderProfile{"work": profile}
	if got := cfg.ActiveLLM(); !reflect.DeepEqual(got, LLMProvider(profile)) {
		t.Fatalf("selected profile was altered:\ngot     %+v\nprofile %+v", got, profile)
	}
	// An unset profile field stays unset; the base block does not
	// fill it in.
	cfg.ProviderProfiles = map[string]ProviderProfile{"work": {Model: "other"}}
	kept := cfg.ActiveLLM()
	if kept.Model != "other" || kept.URL != "" || kept.ServiceTier != "" {
		t.Fatalf("profile inherited base fields: %+v", kept)
	}
}
