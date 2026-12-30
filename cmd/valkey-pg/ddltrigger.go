package main

import (
	"context"
	"flag"
	"fmt"
	"time"

	"github.com/meet-bhagdev/valkey-pg/internal/cdc"
)

// cmdDDLTrigger installs (or removes) the DDL event trigger as a role that
// may create event triggers, so the proxy itself can run as a role that
// may not. Run it once per database the proxy follows.
func cmdDDLTrigger(args []string) error {
	fs := flag.NewFlagSet("install-ddl-trigger", flag.ExitOnError)
	f := addDBFlags(fs)
	remove := fs.Bool("remove", false, "drop the trigger, its function and the empty valkey_pg schema instead")
	_ = fs.Parse(args)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cfg, err := f.config(ctx)
	if err != nil {
		return err
	}
	c, err := cfg.Connect(ctx)
	if err != nil {
		return err
	}
	defer c.Close(context.Background())
	if _, err := c.Exec(ctx, `SET lock_timeout = '5s'`); err != nil {
		return err
	}
	if *remove {
		if err := cdc.RemoveDDLTrigger(ctx, c); err != nil {
			return fmt.Errorf("remove DDL event trigger: %w", err)
		}
		fmt.Printf("✓ DDL event trigger removed from %s\n", cfg.Database)
		return nil
	}
	if err := cdc.InstallDDLTrigger(ctx, c); err != nil {
		return fmt.Errorf("install DDL event trigger (needs superuser, or rds_superuser on RDS): %w", err)
	}
	fmt.Printf("✓ DDL event trigger valkey_pg_ddl installed in %s as %s\n", cfg.Database, cfg.User)
	return nil
}
