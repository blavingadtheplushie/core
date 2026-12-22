package tools

import (
	"strings"
	"testing"
)

func TestMCPDescriptionAdvertisesDealabsToolNames(t *testing.T) {
	d := vaultDeps(t)
	if err := d.St.SetSetting(mcpSettingKey, `[{"name":"dealabs","url":"https://deals.example/mcp","description":"public deals","enabled":true}]`); err != nil {
		t.Fatal(err)
	}
	got := d.mcpDescription()
	for _, want := range []string{"dealabs_deals", "dealabs_group", "dealabs_search", "feed=hot|new|vouchers", "no hot_deals or search_deals"} {
		if !strings.Contains(got, want) {
			t.Errorf("description missing %q: %s", want, got)
		}
	}
}

func TestMCPDescriptionLeavesOtherServersAlone(t *testing.T) {
	d := vaultDeps(t)
	if err := d.St.SetSetting(mcpSettingKey, `[{"name":"other","url":"https://other.example/mcp","description":"other server","enabled":true}]`); err != nil {
		t.Fatal(err)
	}
	got := d.mcpDescription()
	if strings.Contains(got, "hot_deals") || !strings.Contains(got, "other server") {
		t.Fatalf("unexpected description: %s", got)
	}
}
