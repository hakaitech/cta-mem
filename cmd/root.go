package cmd

import (
	"context"
	"fmt"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"
)

// Version is set at build time via -ldflags.
var Version = "dev"

var OutputJSON bool

var rootCmd = &cobra.Command{
	Use:     "cta-mem",
	Short:   "CTA agent memory manager",
	Long:    "CLI tool to manage CTA agent memory stored in PostgreSQL.",
	Version: Version,
}

func init() {
	rootCmd.PersistentFlags().BoolVarP(&OutputJSON, "json", "j", false, "Output in JSON format")
}

func Execute() {
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func getPool(ctx context.Context) (*pgxpool.Pool, error) {
	dsn := os.Getenv("CTA_DB_URL")
	if dsn == "" {
		dsn = "postgres://cta:cta_local@localhost:5433/cta_memory"
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("unable to connect to database: %w", err)
	}
	return pool, nil
}
