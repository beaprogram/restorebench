package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: restorebench {backup|list|verify|restore} --repo DIR [--source DIR|--id SNAPSHOT --out DIR]")
	}
	command := args[0]
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	repo := flags.String("repo", "", "repository directory")
	source := flags.String("source", "", "source directory for backup")
	id := flags.String("id", "", "snapshot ID")
	out := flags.String("out", "", "new restore directory")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if *repo == "" || flags.NArg() != 0 {
		return errors.New("provide --repo DIR")
	}
	switch command {
	case "backup":
		if *source == "" {
			return errors.New("provide --source DIR")
		}
		src, err := canonical(*source)
		if err != nil {
			return err
		}
		dst, err := canonical(*repo)
		if err != nil {
			return err
		}
		if inside(src, dst) || inside(dst, src) {
			return errors.New("source and repository must be separate directory trees")
		}
	case "verify", "restore":
		if *id == "" || (command == "restore" && *out == "") {
			return errors.New("provide --id SNAPSHOT and --out DIR when restoring")
		}
	case "list":
	default:
		return fmt.Errorf("unknown command %q", command)
	}
	store, err := openStore(*repo)
	if err != nil {
		return err
	}
	defer store.db.Close()
	var result any
	switch command {
	case "backup":
		result, err = store.backup(ctx, *source)
	case "list":
		result, err = store.snapshots(ctx)
	case "verify":
		err = store.verify(ctx, *id)
		result = map[string]string{"id": *id, "status": "verified"}
	case "restore":
		err = store.restore(ctx, *id, *out)
		result = map[string]string{"id": *id, "status": "restored", "destination": *out}
	}
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(result)
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "restorebench:", err)
		os.Exit(1)
	}
}
