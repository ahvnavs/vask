package daemon

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vask-ai/vask/internal/ipc"
	"github.com/vask-ai/vask/internal/store"
	"github.com/vask-ai/vask/internal/vault"
)

func TestSessionExportRedactsStoredData(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	redactor := vault.NewRedactor()
	tracked := "fixture-private-value"
	bearer := "export-fixture-token"
	apiKey := "ghp_" + strings.Repeat("f", 24)
	redactor.Track(tracked)
	session, err := db.CreateSession(ctx, store.CreateSessionParams{
		Title: tracked, WorkspaceRoot: t.TempDir(), Model: apiKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	event, err := db.AppendEvent(ctx, store.AppendEventInput{
		SessionID: session.SessionID, OpID: tracked, Type: "tool.completed",
		Payload: map[string]any{"output": []string{"Bearer " + bearer, apiKey, tracked}},
	})
	if err != nil {
		t.Fatal(err)
	}

	d := Daemon{store: db, redactor: redactor}
	result, rpcErr := d.sessionExport(ctx, ipc.SessionExportParams{SessionID: session.SessionID})
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{tracked, bearer, apiKey} {
		if strings.Contains(string(data), secret) {
			t.Fatal("export exposed an unredacted fixture secret")
		}
	}
	if len(result.Events) != 2 || !strings.Contains(string(result.Events[1].Payload), "[REDACTED]") {
		t.Fatal("expected both events and a redacted tool payload")
	}
	replayed, err := db.ReplayEvents(ctx, session.SessionID, event.Seq-1)
	if err != nil || len(replayed) != 1 || !strings.Contains(string(replayed[0].Payload), bearer) {
		t.Fatal("export changed the underlying event")
	}

	_, rpcErr = d.sessionExport(ctx, ipc.SessionExportParams{SessionID: "../../outside"})
	if rpcErr == nil || rpcErr.Code != ipc.CodeSessionNotFound {
		t.Fatal("expected path-like IDs to be treated as missing session keys")
	}
}
