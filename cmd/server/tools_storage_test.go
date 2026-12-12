package main

import (
	"regexp"
	"strings"
	"testing"
)

func TestStorageAccountNameFor(t *testing.T) {
	a := storageAccountNameFor("00000000-0000-0000-0000-000000000000", "pata-pittsburgh")
	b := storageAccountNameFor("00000000-0000-0000-0000-000000000000", "PATA-Pittsburgh")
	c := storageAccountNameFor("00000000-0000-0000-0000-000000000000", "pata-cleveland")
	if !regexp.MustCompile(`^[a-z0-9]{3,24}$`).MatchString(a) {
		t.Fatalf("invalid storage account name %q", a)
	}
	if a != b {
		t.Errorf("name must not depend on case: %q vs %q", a, b)
	}
	if a == c {
		t.Errorf("different apps got the same account %q", a)
	}
}

func TestLitestreamScripts(t *testing.T) {
	url := litestreamReplicaURL("stsbxabc")
	if url != "abs://stsbxabc@litestream/app.db" {
		t.Fatalf("replica url = %q", url)
	}
	init := litestreamInitScript(url)
	for _, want := range []string{"umask 000", "litestream restore -if-replica-exists -o /data/app.db", url, "chmod 0666 /data/app.db"} {
		if !strings.Contains(init, want) {
			t.Errorf("init script missing %q: %s", want, init)
		}
	}
	side := litestreamSidecarScript(url)
	if !strings.Contains(side, "exec litestream replicate /data/app.db '"+url+"'") || !strings.Contains(side, "umask 000") {
		t.Errorf("sidecar script = %s", side)
	}
}

func TestUpsertEnvKeepsOthersAndReplaces(t *testing.T) {
	existing := []any{
		map[string]any{"name": "REDIS_HOST", "value": "redis"},
		map[string]any{"name": "DATABASE_PATH", "value": "/old.db"},
		map[string]any{"name": "API_KEY", "secretRef": "api-key"},
	}
	got := upsertEnv(existing, map[string]string{"DATABASE_PATH": "/data/app.db", "DATABASE_URL": "sqlite:////data/app.db"})
	names := map[string]map[string]any{}
	for _, e := range got {
		m := e.(map[string]any)
		names[m["name"].(string)] = m
	}
	if len(got) != 4 {
		t.Fatalf("want 4 env vars, got %d: %v", len(got), got)
	}
	if names["DATABASE_PATH"]["value"] != "/data/app.db" {
		t.Errorf("DATABASE_PATH not replaced: %v", names["DATABASE_PATH"])
	}
	if names["API_KEY"]["secretRef"] != "api-key" || names["REDIS_HOST"]["value"] != "redis" {
		t.Errorf("existing env vars not kept: %v", got)
	}
}

func TestHasVolume(t *testing.T) {
	tpl := map[string]any{"volumes": []any{map[string]any{"name": "litestream-data", "storageType": "EmptyDir"}}}
	if !hasVolume(tpl, "litestream-data") || hasVolume(tpl, "other") || hasVolume(map[string]any{}, "litestream-data") {
		t.Error("hasVolume wrong")
	}
}
