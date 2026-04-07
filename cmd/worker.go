package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

var workerWatch bool

func init() {
	workerCmd.Flags().BoolVar(&workerWatch, "watch", false, "Run in loop: check every 30s for pending embeddings")
	rootCmd.AddCommand(workerCmd)
}

var workerCmd = &cobra.Command{
	Use:   "worker",
	Short: "Background embedding worker",
	Long: `Embed all memories missing embeddings.

  cta-mem worker           Run once: embed all pending, then exit
  cta-mem worker --watch   Run in loop: check every 30s for pending, embed them`,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Graceful shutdown on SIGINT/SIGTERM
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		go func() {
			<-sigCh
			fmt.Println("\n[worker] Shutting down...")
			cancel()
		}()

		pool, err := getPool(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		if !workerWatch {
			// Single run
			fmt.Println("[worker] Checking for pending embeddings...")
			return embedAllPending(ctx, pool)
		}

		// Watch mode: loop until context cancelled
		for {
			select {
			case <-ctx.Done():
				fmt.Println("[worker] Stopped.")
				return nil
			default:
			}

			var pending int
			err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM memories WHERE embedding IS NULL`).Scan(&pending)
			if err != nil {
				// Context cancelled during query is expected on shutdown
				if ctx.Err() != nil {
					fmt.Println("[worker] Stopped.")
					return nil
				}
				return fmt.Errorf("[worker] count query failed: %w", err)
			}

			fmt.Printf("[worker] Checking for pending embeddings... found %d\n", pending)

			if pending > 0 {
				if err := embedAllPending(ctx, pool); err != nil {
					if ctx.Err() != nil {
						fmt.Println("[worker] Stopped.")
						return nil
					}
					fmt.Printf("[worker] Error during embedding: %v\n", err)
				}
			} else {
				fmt.Println("[worker] All embeddings up to date. Sleeping 30s...")
			}

			select {
			case <-ctx.Done():
				fmt.Println("[worker] Stopped.")
				return nil
			case <-time.After(30 * time.Second):
			}
		}
	},
}
