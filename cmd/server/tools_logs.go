package main

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/monitor/azquery"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ---------------------------------------------------------------------------
// get_logs: console logs for a Container App, via Log Analytics.
//
// Container Apps writes console logs to the ContainerAppConsoleLogs_CL table in
// the Log Analytics workspace attached to the environment. That workspace ID
// is AZURE_LOG_ANALYTICS_WORKSPACE_ID; without it this tool errors clearly
// instead of guessing. (Find the ID with:
//   az monitor log-analytics workspace list --query "[].{name:name, id:customerId}")
// ---------------------------------------------------------------------------

var revisionNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)

type GetLogsIn struct {
	App          string `json:"app" jsonschema:"Container App name in the sandbox resource group"`
	Revision     string `json:"revision,omitempty" jsonschema:"Optional revision name to filter to. Default: all revisions."`
	Tail         int    `json:"tail,omitempty" jsonschema:"Max lines to return, 1-500. Default: 50."`
	SinceMinutes int    `json:"since_minutes,omitempty" jsonschema:"Look back this many minutes, 1-1440. Default: 60."`
}

type LogLine struct {
	Time      string `json:"time"`
	Revision  string `json:"revision"`
	Container string `json:"container"`
	Message   string `json:"message"`
}

type GetLogsOut struct {
	App   string    `json:"app"`
	Lines []LogLine `json:"lines"`
	Count int       `json:"count"`
}

func getLogs(ctx context.Context, req *mcp.CallToolRequest, in GetLogsIn) (*mcp.CallToolResult, GetLogsOut, error) {
	if err := validateAppName(in.App); err != nil {
		return nil, GetLogsOut{}, err
	}
	if in.Revision != "" && !revisionNameRe.MatchString(in.Revision) {
		return nil, GetLogsOut{}, fmt.Errorf("invalid revision name %q", in.Revision)
	}
	tail := in.Tail
	if tail == 0 {
		tail = 50
	}
	if tail < 1 || tail > 500 {
		return nil, GetLogsOut{}, fmt.Errorf("tail must be between 1 and 500, got %d", tail)
	}
	since := in.SinceMinutes
	if since == 0 {
		since = 60
	}
	if since < 1 || since > 1440 {
		return nil, GetLogsOut{}, fmt.Errorf("since_minutes must be between 1 and 1440, got %d", since)
	}

	clients, err := getAzureClients(os.Getenv)
	if err != nil {
		return nil, GetLogsOut{}, err
	}
	logsClient, err := clients.logsClient()
	if err != nil {
		return nil, GetLogsOut{}, err
	}

	// App/revision names are validated to alphanumerics + hyphen, so
	// interpolating them into the KQL string is safe.
	// ContainerAppConsoleLogs_CL is the table a Container Apps environment
	// writes to when its log destination is Log Analytics (the default from
	// `az containerapp env create`); its columns carry the _s suffix.
	query := fmt.Sprintf("ContainerAppConsoleLogs_CL | where ContainerAppName_s == '%s'", in.App)
	if in.Revision != "" {
		query += fmt.Sprintf(" | where RevisionName_s == '%s'", in.Revision)
	}
	query += fmt.Sprintf(" | order by TimeGenerated desc | take %d | project TimeGenerated, RevisionName_s, ContainerName_s, Log_s", tail)

	end := time.Now().UTC()
	start := end.Add(-time.Duration(since) * time.Minute)
	resp, err := logsClient.QueryWorkspace(ctx, clients.cfg.WorkspaceID, azquery.Body{
		Query:    to.Ptr(query),
		Timespan: to.Ptr(azquery.NewTimeInterval(start, end)),
	}, nil)
	if err != nil {
		return nil, GetLogsOut{}, fmt.Errorf("Log Analytics query failed: %w", err)
	}
	if resp.Error != nil {
		return nil, GetLogsOut{}, fmt.Errorf("Log Analytics query failed: %s", resp.Error.Error())
	}

	out := GetLogsOut{App: in.App, Lines: []LogLine{}}
	if len(resp.Tables) == 0 {
		return nil, out, nil
	}
	table := resp.Tables[0]
	colIdx := map[string]int{}
	for i, col := range table.Columns {
		if col != nil && col.Name != nil {
			colIdx[*col.Name] = i
		}
	}
	get := func(row azquery.Row, name string) string {
		i, ok := colIdx[name]
		if !ok || i >= len(row) || row[i] == nil {
			return ""
		}
		if s, ok := row[i].(string); ok {
			return s
		}
		return fmt.Sprintf("%v", row[i])
	}
	// Rows come back newest-first; reverse so the agent reads them in order.
	for i := len(table.Rows) - 1; i >= 0; i-- {
		row := table.Rows[i]
		out.Lines = append(out.Lines, LogLine{
			Time:      get(row, "TimeGenerated"),
			Revision:  get(row, "RevisionName_s"),
			Container: get(row, "ContainerName_s"),
			Message:   get(row, "Log_s"),
		})
	}
	out.Count = len(out.Lines)
	return nil, out, nil
}
