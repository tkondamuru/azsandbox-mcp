package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ---------------------------------------------------------------------------
// attach_storage: persistent SQLite for a sandbox app (Litestream → Blob).
//
// The app sees only a local path:
//
//	DATABASE_PATH=/data/app.db
//	DATABASE_URL=sqlite:////data/app.db
//
// Behind it (all wired by this tool, no change to the app image):
//
//	replica of <app>
//	├─ init:    litestream-restore  — restores /data/app.db from Blob, then exits
//	├─ app:     the app's container — reads/writes /data/app.db
//	└─ sidecar: litestream          — streams every change back to Blob (~1s)
//	   /data = EmptyDir volume shared by all three (fast local disk)
//
// Storage design ("option A"): ONE STORAGE ACCOUNT PER APP. Litestream's
// Azure support takes the storage account key (or managed identity, v0.5+;
// no SAS). A per-app account means that key opens only this app's data, and
// the key is given ONLY to the two Litestream containers as a secret-backed
// env var — the app container never sees it. Storage accounts have no fixed
// cost. The MCP identity already has Contributor on the sandbox RG, which is
// enough to create the account, its container, read its keys and patch the
// app — no new roles.
//
// Detached like the other tools (no waits in the server): a call does what
// it can and returns. If the new storage account is still provisioning,
// it says so — call attach_storage again (idempotent). Otherwise it starts
// the app update and returns the new revision name; poll get_app_images.
//
// Rules enforced:
//   - max_replicas is forced to 1: SQLite has a single writer, and two
//     replicas streaming to one replica path would corrupt it.
//   - The database lives on local EmptyDir disk, never on a network share.
//   - Restore runs on every replica start, so scale-to-zero is safe.
//
// Known limits (documented in the tool output):
//   - ~1s of writes can be lost on a hard crash.
//   - During swap_image, old and new revisions overlap briefly; writes made
//     to the OLD revision in that window can be lost.
//   - Database size is bounded by the replica's ephemeral disk.
// ---------------------------------------------------------------------------

const (
	storageAPIVersion     = "2023-05-01"
	litestreamVolume      = "litestream-data"
	litestreamMount       = "/data"
	litestreamDBFile      = "/data/app.db"
	litestreamContainer   = "litestream" // blob container inside the per-app account
	litestreamSecretName  = "litestream-account-key"
	litestreamSidecarName = "litestream"
	litestreamInitName    = "litestream-restore"
)

type AttachStorageIn struct {
	App             string `json:"app" jsonschema:"Container App name in the sandbox resource group"`
	Kind            string `json:"kind,omitempty" jsonschema:"sqlite (default and only option for now): persistent SQLite at DATABASE_PATH, replicated to Blob by Litestream."`
	LitestreamImage string `json:"litestream_image,omitempty" jsonschema:"Litestream image in this ACR as repo:tag, e.g. litestream/litestream:0.5.2. Import it first with import_public_image (source litestream/litestream:<version>). Default: AZURE_LITESTREAM_IMAGE if set."`
}

type AttachStorageOut struct {
	App             string   `json:"app"`
	Kind            string   `json:"kind"`
	StorageAccount  string   `json:"storage_account"`
	ReplicaURL      string   `json:"replica_url"`
	DatabasePath    string   `json:"database_path"`
	EnvVars         []string `json:"env_vars_for_app"`
	Revision        string   `json:"new_revision,omitempty"`
	AlreadyAttached bool     `json:"already_attached"`
	Status          string   `json:"status"`
	Notes           []string `json:"notes"`
}

// storageAccountNameFor derives a deterministic, globally-unique-enough
// storage account name for an app: "stsbx" + 16 hex chars (21 chars, within
// the 3-24 lowercase alphanumeric rule). Same app + subscription → same
// name, so a re-run finds the account it created.
func storageAccountNameFor(subscriptionID, app string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(subscriptionID) + "/" + strings.ToLower(app)))
	return "stsbx" + hex.EncodeToString(sum[:])[:16]
}

func litestreamReplicaURL(account string) string {
	return fmt.Sprintf("abs://%s@%s/app.db", account, litestreamContainer)
}

// litestreamInitScript restores the database (only if a replica exists),
// then makes /data and the database writable by any user: Litestream runs
// as root, but many app images (e.g. distroless :nonroot) do not.
func litestreamInitScript(replicaURL string) string {
	return "set -e; umask 000; " +
		"if [ ! -s " + litestreamDBFile + " ]; then rm -f " + litestreamDBFile + "; litestream restore -if-replica-exists -o " + litestreamDBFile + " '" + replicaURL + "'; fi; " +
		"touch " + litestreamDBFile + "; chmod 0777 " + litestreamMount + "; chmod 0666 " + litestreamDBFile + "*"
}

// litestreamSidecarScript replicates continuously. umask 000 so the -wal /
// -shm files Litestream may create stay writable by a non-root app.
func litestreamSidecarScript(replicaURL string) string {
	return "umask 000; exec litestream replicate " + litestreamDBFile + " '" + replicaURL + "'"
}

func attachStorage(ctx context.Context, req *mcp.CallToolRequest, in AttachStorageIn) (*mcp.CallToolResult, AttachStorageOut, error) {
	if err := validateAppName(in.App); err != nil {
		return nil, AttachStorageOut{}, err
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if kind == "" {
		kind = "sqlite"
	}
	if kind != "sqlite" {
		return nil, AttachStorageOut{}, fmt.Errorf("kind %q is not supported yet: use sqlite", in.Kind)
	}
	clients, err := getAzureClients(os.Getenv)
	if err != nil {
		return nil, AttachStorageOut{}, err
	}

	litestreamImage := strings.TrimSpace(in.LitestreamImage)
	if litestreamImage == "" {
		litestreamImage = strings.TrimSpace(os.Getenv("AZURE_LITESTREAM_IMAGE"))
	}
	if litestreamImage == "" {
		return nil, AttachStorageOut{}, fmt.Errorf("litestream_image is required: first run import_public_image with source litestream/litestream:<version> (a pinned 0.5.x tag from Docker Hub), then pass litestream_image litestream/litestream:<version>")
	}
	ref, err := parseImageRef(litestreamImage, clients.cfg.acrLoginServer())
	if err != nil {
		return nil, AttachStorageOut{}, err
	}
	if ref.Digest == "" {
		digest, err := clients.resolveTagToDigest(ctx, ref.Repository, ref.Tag)
		if err != nil {
			return nil, AttachStorageOut{}, fmt.Errorf("%w — import it first with import_public_image (source litestream/%s)", err, strings.TrimPrefix(ref.Repository+":"+ref.Tag, "litestream/"))
		}
		ref.Digest = digest
	}
	lsImage := ref.String(clients.cfg.acrLoginServer())

	account := storageAccountNameFor(clients.cfg.SubscriptionID, in.App)
	replicaURL := litestreamReplicaURL(account)
	out := AttachStorageOut{
		App: in.App, Kind: kind, StorageAccount: account, ReplicaURL: replicaURL,
		DatabasePath: litestreamDBFile,
		EnvVars:      []string{"DATABASE_PATH=" + litestreamDBFile, "DATABASE_URL=sqlite:///" + litestreamDBFile},
		Notes: []string{
			"max_replicas is now 1: SQLite allows a single writer.",
			"Open the database with journal_mode=WAL and busy_timeout=5000; do not delete the -wal file.",
			"About 1 second of writes can be lost on a hard crash.",
			"During swap_image the old and new revisions overlap briefly; writes to the OLD revision in that window can be lost.",
			"The Litestream sidecar adds 0.25 vCPU / 0.5Gi to each running replica (still $0 while scaled to zero).",
			"Database size is limited by the replica's ephemeral disk (a few GiB).",
		},
	}

	// --- 1. read the app (full JSON) and its secrets ------------------------
	status, raw, err := clients.armDo(ctx, http.MethodGet, clients.armAppURL(in.App), nil)
	if err != nil {
		return nil, out, fmt.Errorf("could not read app %q: %w", in.App, err)
	}
	if status != http.StatusOK {
		return nil, out, armError(status, raw, "reading app "+in.App)
	}
	var app struct {
		Location   string `json:"location"`
		Properties struct {
			LatestRevisionName string         `json:"latestRevisionName"`
			Template           map[string]any `json:"template"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &app); err != nil {
		return nil, out, fmt.Errorf("could not parse app %q: %w", in.App, err)
	}
	template := app.Properties.Template
	if template == nil {
		return nil, out, fmt.Errorf("app %q has no template", in.App)
	}
	if hasVolume(template, litestreamVolume) {
		out.AlreadyAttached = true
		out.Status = "already attached: the app already has Litestream storage; nothing changed"
		return nil, out, nil
	}
	containers, _ := template["containers"].([]any)
	if len(containers) == 0 {
		return nil, out, fmt.Errorf("app %q has no containers", in.App)
	}

	// --- 2. per-app storage account + blob container + key ------------------
	ready, err := clients.ensureStorageAccount(ctx, account, app.Location, in.App)
	if err != nil {
		return nil, out, err
	}
	if !ready {
		out.Status = "storage_provisioning: storage account " + account + " is being created; call attach_storage again in about 30 seconds (it is safe to repeat)"
		return nil, out, nil
	}
	if err := clients.ensureBlobContainer(ctx, account, litestreamContainer); err != nil {
		return nil, out, err
	}
	key, err := clients.storageAccountKey(ctx, account)
	if err != nil {
		return nil, out, err
	}
	secrets, err := clients.appSecretsWith(ctx, in.App, litestreamSecretName, key)
	if err != nil {
		return nil, out, err
	}

	// --- 3. rewrite the template -----------------------------------------------
	mount := []any{map[string]any{"volumeName": litestreamVolume, "mountPath": litestreamMount}}
	lsEnv := []any{map[string]any{"name": "LITESTREAM_AZURE_ACCOUNT_KEY", "secretRef": litestreamSecretName}}
	lsResources := map[string]any{"cpu": 0.25, "memory": "0.5Gi"}

	// app container (the first one): env + mount, nothing else changes
	appC, _ := containers[0].(map[string]any)
	if appC == nil {
		return nil, out, fmt.Errorf("app %q has an unreadable container definition", in.App)
	}
	appC["env"] = upsertEnv(appC["env"], map[string]string{
		"DATABASE_PATH": litestreamDBFile,
		"DATABASE_URL":  "sqlite:///" + litestreamDBFile,
	})
	appC["volumeMounts"] = append(asSlice(appC["volumeMounts"]), mount...)
	containers[0] = appC

	// sidecar
	containers = append(containers, map[string]any{
		"name": litestreamSidecarName, "image": lsImage,
		"command": []any{"/bin/sh", "-c"}, "args": []any{litestreamSidecarScript(replicaURL)},
		"env": lsEnv, "resources": lsResources, "volumeMounts": mount,
	})
	template["containers"] = containers

	// init container
	template["initContainers"] = append(asSlice(template["initContainers"]), map[string]any{
		"name": litestreamInitName, "image": lsImage,
		"command": []any{"/bin/sh", "-c"}, "args": []any{litestreamInitScript(replicaURL)},
		"env": lsEnv, "resources": lsResources, "volumeMounts": mount,
	})

	// shared local volume
	template["volumes"] = append(asSlice(template["volumes"]), map[string]any{
		"name": litestreamVolume, "storageType": "EmptyDir",
	})

	// single writer
	scale, _ := template["scale"].(map[string]any)
	if scale == nil {
		scale = map[string]any{}
	}
	scale["maxReplicas"] = 1
	if minR, ok := scale["minReplicas"].(float64); ok && minR > 1 {
		scale["minReplicas"] = 1
	}
	template["scale"] = scale

	// a fresh suffix, so the new revision name is known without polling
	suffix := revisionSuffix("storage")
	template["revisionSuffix"] = suffix

	// --- 4. PATCH secrets + template, wait for the new revision ---------------
	body := map[string]any{"properties": map[string]any{
		"configuration": map[string]any{"secrets": secrets},
		"template":      template,
	}}
	status, raw, err = clients.armDo(ctx, http.MethodPatch, clients.armAppURL(in.App), body)
	if err != nil {
		return nil, out, fmt.Errorf("could not update app %q: %w", in.App, err)
	}
	if status != http.StatusOK && status != http.StatusAccepted && status != http.StatusCreated {
		return nil, out, armError(status, raw, "attaching storage to "+in.App)
	}
	out.Revision = in.App + "--" + suffix
	log.Printf("attach_storage app=%s account=%s new_revision=%q update started", in.App, account, out.Revision)
	out.Status = "update started: new revision " + out.Revision + " adds the persistent SQLite database at " + litestreamDBFile + "; confirm it is healthy with get_app_images (the litestream-restore and litestream containers log to get_logs)"
	return nil, out, nil
}

// --- storage account helpers (direct ARM) --------------------------------------

func (c *azureClients) storageAccountURL(account string) string {
	return fmt.Sprintf("https://management.azure.com/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Storage/storageAccounts/%s",
		c.cfg.SubscriptionID, c.cfg.SandboxRG, account)
}

// ensureStorageAccount creates (or re-applies) the per-app storage account
// and reports whether it is provisioned yet. It never waits: a new account
// takes ~20-30s, and the caller simply calls attach_storage again.
// Idempotent: a PUT to an account this sandbox already owns re-applies the
// same settings.
func (c *azureClients) ensureStorageAccount(ctx context.Context, account, location, app string) (ready bool, err error) {
	url := c.storageAccountURL(account) + "?api-version=" + storageAPIVersion
	if state, err := c.storageAccountState(ctx, url); err == nil && strings.EqualFold(state, "Succeeded") {
		return true, nil
	}
	body := map[string]any{
		"location": location,
		"sku":      map[string]any{"name": "Standard_LRS"},
		"kind":     "StorageV2",
		"tags":     map[string]string{"createdBy": "azsandbox-mcp", "app": app, "purpose": "litestream"},
		"properties": map[string]any{
			"allowBlobPublicAccess":    false,
			"minimumTlsVersion":        "TLS1_2",
			"supportsHttpsTrafficOnly": true,
			"allowSharedKeyAccess":     true, // Litestream authenticates with the account key
			"accessTier":               "Hot",
		},
	}
	status, raw, err := c.armDo(ctx, http.MethodPut, url, body)
	if err != nil {
		return false, fmt.Errorf("could not create storage account %q: %w", account, err)
	}
	if status != http.StatusOK && status != http.StatusAccepted && status != http.StatusCreated {
		return false, fmt.Errorf("%w (if the name is taken outside this sandbox or Microsoft.Storage is not registered, see deploy/grant-roles.ps1)", armError(status, raw, "creating storage account "+account))
	}
	log.Printf("attach_storage account=%s create requested (HTTP %d)", account, status)
	state, err := c.storageAccountState(ctx, url)
	return err == nil && strings.EqualFold(state, "Succeeded"), nil
}

// storageAccountState reads a storage account's provisioning state; a
// missing account is an error the caller treats as "not ready".
func (c *azureClients) storageAccountState(ctx context.Context, url string) (string, error) {
	status, raw, err := c.armDo(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", armError(status, raw, "reading storage account")
	}
	var a struct {
		Properties struct {
			ProvisioningState string `json:"provisioningState"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", err
	}
	return a.Properties.ProvisioningState, nil
}

func (c *azureClients) ensureBlobContainer(ctx context.Context, account, container string) error {
	url := c.storageAccountURL(account) + "/blobServices/default/containers/" + container + "?api-version=" + storageAPIVersion
	status, raw, err := c.armDo(ctx, http.MethodPut, url, map[string]any{"properties": map[string]any{"publicAccess": "None"}})
	if err != nil {
		return fmt.Errorf("could not create blob container %q: %w", container, err)
	}
	if status != http.StatusOK && status != http.StatusCreated {
		return armError(status, raw, "creating blob container "+container)
	}
	return nil
}

func (c *azureClients) storageAccountKey(ctx context.Context, account string) (string, error) {
	url := c.storageAccountURL(account) + "/listKeys?api-version=" + storageAPIVersion
	status, raw, err := c.armDo(ctx, http.MethodPost, url, nil)
	if err != nil {
		return "", fmt.Errorf("could not read keys of storage account %q: %w", account, err)
	}
	if status != http.StatusOK {
		return "", armError(status, raw, "reading keys of storage account "+account)
	}
	var r struct {
		Keys []struct {
			Value string `json:"value"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(raw, &r); err != nil || len(r.Keys) == 0 || r.Keys[0].Value == "" {
		return "", fmt.Errorf("storage account %q returned no key", account)
	}
	return r.Keys[0].Value, nil
}

// appSecretsWith returns the app's FULL secrets list (values included, via
// listSecrets — a GET never returns them) with one secret added or
// replaced. A PATCH replaces the whole secrets array, so every existing
// secret must be sent back or it would be deleted.
func (c *azureClients) appSecretsWith(ctx context.Context, app, name, value string) ([]any, error) {
	url := fmt.Sprintf("https://management.azure.com/subscriptions/%s/resourceGroups/%s/providers/Microsoft.App/containerApps/%s/listSecrets?api-version=%s",
		c.cfg.SubscriptionID, c.cfg.SandboxRG, app, containerAppsAPIVersion)
	status, raw, err := c.armDo(ctx, http.MethodPost, url, nil)
	if err != nil {
		return nil, fmt.Errorf("could not list secrets of app %q: %w", app, err)
	}
	if status != http.StatusOK {
		return nil, armError(status, raw, "listing secrets of app "+app)
	}
	var r struct {
		Value []map[string]any `json:"value"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("could not parse secrets of app %q: %w", app, err)
	}
	out := []any{}
	for _, s := range r.Value {
		if n, _ := s["name"].(string); strings.EqualFold(n, name) {
			continue
		}
		// Key Vault references come back without a value; send them as
		// references, never with an empty value.
		if v, _ := s["value"].(string); v == "" {
			delete(s, "value")
		}
		out = append(out, s)
	}
	return append(out, map[string]any{"name": name, "value": value}), nil
}

// --- small JSON helpers ------------------------------------------------------------

func asSlice(v any) []any {
	if s, ok := v.([]any); ok {
		return s
	}
	return []any{}
}

func hasVolume(template map[string]any, name string) bool {
	for _, v := range asSlice(template["volumes"]) {
		if m, ok := v.(map[string]any); ok {
			if n, _ := m["name"].(string); n == name {
				return true
			}
		}
	}
	return false
}

// upsertEnv sets plain env vars on a container's env list, replacing any
// existing entry with the same name and keeping everything else.
func upsertEnv(existing any, set map[string]string) []any {
	out := []any{}
	for _, e := range asSlice(existing) {
		if m, ok := e.(map[string]any); ok {
			if n, _ := m["name"].(string); n != "" {
				if _, replace := set[n]; replace {
					continue
				}
			}
		}
		out = append(out, e)
	}
	names := make([]string, 0, len(set))
	for n := range set {
		names = append(names, n)
	}
	// deterministic order
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			if names[j] < names[i] {
				names[i], names[j] = names[j], names[i]
			}
		}
	}
	for _, n := range names {
		out = append(out, map[string]any{"name": n, "value": set[n]})
	}
	return out
}
