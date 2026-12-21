package config

import (
	"reflect"
	"testing"
)

// Every profile field round-trips through the overlay, including the
// reasoning vocabulary and service tier the hand copies dropped. The
// fixture is built by reflection so a field added later is covered
// without updating this test: if the overlay ever goes back to naming
// fields, the new field fails here instead of vanishing on one surface.
func TestProfileOverlayRoundTripsEveryField(t *testing.T) {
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
	merged := mergeProfile(LLMProvider{}, profile)
	if !reflect.DeepEqual(merged, LLMProvider(profile)) {
		t.Fatalf("overlay dropped fields:\nmerged  %+v\nprofile %+v", merged, profile)
	}
	// An unset profile field keeps the base value.
	kept := mergeProfile(profile, ProviderProfile{Model: "other"})
	if kept.Model != "other" || kept.ServiceTier != profile.ServiceTier ||
		len(kept.ReasoningEfforts) != 2 || !kept.ReasoningMandatory {
		t.Fatalf("overlay clobbered base fields: %+v", kept)
	}
}
