package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"blavingad/internal/core"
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

func TestMCPAddAcceptsServerAndNameAlias(t *testing.T) {
	for _, tc := range []struct {
		name string
		args string
	}{
		{"server field", `{"action":"add","server":"My Server","url":"https://one.example/mcp","auth":"none"}`},
		{"name alias", `{"action":"add","name":"My Server","url":"https://two.example/mcp","auth":"none"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := vaultDeps(t)
			d.registerMCPTool()
			tool, ok := d.Reg.Get("mcp")
			if !ok {
				t.Fatal("mcp tool not registered")
			}
			out, err := tool.Handler(context.Background(), &core.RunContext{Source: "self"}, json.RawMessage(tc.args))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out, "saved server my-server") {
				t.Fatalf("unexpected output: %s", out)
			}
			servers := d.MCPServers()
			if len(servers) != 1 || servers[0].Name != "my-server" {
				t.Fatalf("unexpected servers: %+v", servers)
			}
		})
	}
}

func TestMCPAddValidationNamesMissingField(t *testing.T) {
	for _, tc := range []struct {
		name string
		args string
		want string
	}{
		{"missing name", `{"action":"add","url":"https://example.com/mcp"}`, "server name is required"},
		{"missing url", `{"action":"add","server":"example"}`, "http(s) url is required"},
		{"invalid url", `{"action":"add","server":"example","url":"ftp://example.com/mcp"}`, "http(s) url is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := vaultDeps(t)
			d.registerMCPTool()
			tool, _ := d.Reg.Get("mcp")
			_, err := tool.Handler(context.Background(), &core.RunContext{Source: "self"}, json.RawMessage(tc.args))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want text %q", err, tc.want)
			}
		})
	}
}
