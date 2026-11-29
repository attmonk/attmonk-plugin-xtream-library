package config

import (
	"encoding/json"
	"strings"
	"testing"
)

// Every stream type is relayed, so no schema offers a way to hand provider
// URLs to the browser.
func TestSchemasNoLongerOfferTheDirectProviderURLSetting(t *testing.T) {
	t.Parallel()

	var category map[string]any
	if err := json.Unmarshal([]byte(categorySettingsJSONSchema), &category); err != nil {
		t.Fatalf("the admin settings schema must be valid JSON: %v", err)
	}
	properties, _ := category["properties"].(map[string]any)
	for _, key := range []string{"allowDirectProviderURLs", "directURLBannerPending"} {
		if _, present := properties[key]; present {
			t.Errorf("the admin settings schema still declares %q", key)
		}
	}
	if strings.Contains(categorySettingsJSONSchema, "credentials") {
		t.Error("the admin settings schema still describes handing credentials to the browser")
	}
	for _, schema := range append(GlobalConfigSchema(), UserConfigSchema()...) {
		if strings.Contains(schema.GetJsonSchema(), "allowDirectProviderURLs") {
			t.Errorf("schema %q still mentions the retired setting", schema.GetKey())
		}
	}
}
