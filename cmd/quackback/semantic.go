package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/gfuener/quack-back/internal/config"
	"github.com/gfuener/quack-back/internal/query"
	"github.com/gfuener/quack-back/internal/semantic"
)

// semanticMatches returns the memories closest in meaning to q, or nil when
// semantic search is off or unavailable (keyword search still works).
func semanticMatches(cfg *config.Config, q string) map[string]float64 {
	if !cfg.Search.Semantic {
		return nil
	}
	m, err := semantic.New(cfg).Search(context.Background(), q, semantic.Candidates)
	if err != nil {
		fmt.Fprintln(os.Stderr, "quackback: semantic search unavailable, using keywords only:", err)
	}
	return m
}

func cmdEmbed(cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("embed", flag.ContinueOnError)
	quiet := fs.Bool("quiet", false, "no output")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if !cfg.Search.Semantic {
		return errors.New("semantic search is off: set  semantic = true  under [search] in " + cfg.Home + "/config.toml")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	eng := semantic.New(cfg)
	if !*quiet {
		fmt.Printf("Embedding memories with %s (fully local; the model is downloaded once into %s)...\n", eng.Model(), cfg.ModelsDir())
	}
	db, err := query.Open(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	start := time.Now()
	n, err := eng.Sync(ctx, db, func(done, total int) {
		if !*quiet {
			fmt.Printf("\r  %d/%d", done, total)
		}
	})
	if !*quiet && n > 0 {
		fmt.Println()
	}
	if err != nil {
		return err
	}
	if !*quiet {
		fmt.Printf("Embedded %d new or changed memories in %s; %d memories searchable by meaning.\n",
			n, time.Since(start).Round(time.Second), eng.Count())
	}
	return nil
}

// syncEmbeddings keeps vectors current in the background of a long-running
// process (the MCP server), so new memories become searchable by meaning.
func syncEmbeddings(ctx context.Context, cfg *config.Config, logErr func(error)) {
	eng := semantic.New(cfg)
	for {
		if db, err := query.Open(cfg); err == nil {
			if _, err := eng.Sync(ctx, db, nil); err != nil && !errors.Is(err, semantic.ErrBusy) && ctx.Err() == nil {
				logErr(fmt.Errorf("embedding memories: %w", err))
			}
			db.Close()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Minute):
		}
	}
}
