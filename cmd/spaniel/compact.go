package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
	"github.com/zfogg/spaniel/internal/telemetry"
)

type compactResult struct {
	BytesBefore int64 `json:"bytes_before"`
	BytesAfter  int64 `json:"bytes_after"`
	Reclaimed   int64 `json:"reclaimed"`
}

func compactSubcommand() *cobra.Command {
	var apiBase string
	cmd := &cobra.Command{
		Use:   "compact",
		Short: "Reclaim deleted rows and rebuild affected database indexes",
		Long: `Checkpoints the database and rebuilds tables containing deleted rows.
Live telemetry, schemas and indexes are preserved. Free blocks may remain in
the database file for subsequent writes; reported sizes are physical file bytes.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			req, err := http.NewRequestWithContext(cmd.Context(), http.MethodPost, apiBase+"/api/settings/compact", http.NoBody)
			if err != nil {
				return fmt.Errorf("create compact request: %w", err)
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := telemetry.HTTPClient(0).Do(req)
			if err != nil {
				return fmt.Errorf("connect to spaniel at %s: %w", apiBase, err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				body, _ := io.ReadAll(resp.Body)
				return fmt.Errorf("compact: %d %s", resp.StatusCode, strings.TrimSpace(string(body)))
			}
			var env struct {
				Data compactResult `json:"data"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
				return fmt.Errorf("decode response: %w", err)
			}
			r := env.Data
			fmt.Fprintf(cmd.OutOrStdout(), "compaction complete\n")
			fmt.Fprintf(cmd.OutOrStdout(), "  before:    %s\n", humanBytes(r.BytesBefore))
			fmt.Fprintf(cmd.OutOrStdout(), "  after:     %s\n", humanBytes(r.BytesAfter))
			fmt.Fprintf(cmd.OutOrStdout(), "  reclaimed: %s\n", humanBytes(r.Reclaimed))
			return nil
		},
	}
	cmd.Flags().StringVar(&apiBase, "api", "http://localhost:8080", "Spaniel API base URL")
	cmd.SilenceUsage = true
	return cmd
}
