package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"

	"github.com/gfuener/quack-back/internal/update"
)

func cmdUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	check := fs.Bool("check", false, "only report whether a newer release exists")
	want := fs.String("version", "", "install this release instead of the latest (e.g. v0.2.0)")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	o := update.Options{Current: version}

	tag := *want
	if tag == "" {
		latest, err := update.Latest(ctx, o)
		if err != nil {
			return err
		}
		tag = latest
	}
	if version == "dev" {
		if *check {
			fmt.Printf("Latest release: %s (this is a development build)\n", tag)
			return nil
		}
		return update.ErrDevBuild
	}
	newer := update.Newer(tag, version)
	if exe, err := os.Executable(); err == nil && !*check {
		if real, err := filepath.EvalSymlinks(exe); err == nil && update.ManagedBy(real) == "Homebrew" {
			if !newer && *want == "" {
				fmt.Printf("quackback %s is already the latest release.\n", version)
				return nil
			}
			return errors.New("this quackback was installed with Homebrew: run  brew upgrade quackback")
		}
	}
	switch {
	case *check && newer:
		fmt.Printf("quackback %s is available (you have %s). Run: quackback update\n", tag, version)
		return nil
	case *check:
		fmt.Printf("quackback %s is the latest release.\n", version)
		return nil
	case *want == "" && !newer:
		fmt.Printf("quackback %s is already the latest release.\n", version)
		return nil
	case tag == version:
		fmt.Printf("quackback %s is already installed.\n", version)
		return nil
	}

	fmt.Printf("Updating quackback %s → %s...\n", version, tag)
	if err := update.Install(ctx, o, tag); err != nil {
		if errors.Is(err, context.Canceled) {
			return errors.New("cancelled; nothing changed")
		}
		return err
	}
	fmt.Printf("Updated to %s (checksum verified).\n", tag)
	fmt.Println("Release notes: https://github.com/gfuener/quack-back/releases/tag/" + tag)
	fmt.Println("To refresh slash commands and agent settings too, run: quackback init  (safe to re-run)")
	return nil
}
