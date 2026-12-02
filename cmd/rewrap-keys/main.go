// Command rewrap-keys moves every server-encrypted blob's DEK onto the current
// master key after a key rotation. It reads the same config.yml as the server:
// encryption.master_key is the key DEKs are moved onto and
// encryption.previous_master_keys are the keys they may still be under. No key
// is taken on the command line, and none is ever printed.
//
// It is a dry run unless -apply is given. Exit status is 0 when every DEK
// opens with a configured key (and, with -apply, every rewrap landed), and 1
// otherwise. See docs/reference.md, "Rotating the master key".
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"

	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/encryption"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/service"
)

func main() {
	configPath := flag.String("config", "config.yml", "server config file")
	apply := flag.Bool("apply", false, "write the rewrapped DEKs (default: dry run)")
	batch := flag.Int("batch", 500, "rows per batch")
	flag.Parse()

	conf, err := config.NewConfig(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if !conf.Encryption.Enabled || conf.Encryption.MasterKey == "" {
		log.Fatal("encryption.enabled and encryption.master_key must be set")
	}
	enc, err := encryption.NewEncryptor(conf.Encryption.MasterKey, conf.Encryption.PreviousMasterKeys...)
	if err != nil {
		log.Fatalf("load master keys: %v", err)
	}

	dbConfig := db.DBConfig{
		Driver:   conf.Database.Driver,
		Host:     conf.Database.Postgres.Host,
		Port:     conf.Database.Postgres.Port,
		User:     conf.Database.Postgres.User,
		Password: conf.Database.Postgres.Password,
		Database: conf.Database.Postgres.Database,
		SSLMode:  conf.Database.Postgres.SSLMode,
	}
	if conf.Database.Driver == "sqlite" || conf.Database.Driver == "" {
		dbConfig.Driver = "sqlite"
		dbConfig.DSN = conf.GetDatabasePath()
	}
	database, err := db.OpenDBWithConfig(dbConfig)
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer database.Close()

	logger, err := zap.NewProduction()
	if err != nil {
		log.Fatalf("logger: %v", err)
	}
	defer logger.Sync()

	report, err := service.RewrapDEKs(context.Background(), database, enc, *apply, *batch, logger)
	if report == nil {
		log.Fatalf("rewrap: %v", err)
	}
	mode := "dry run"
	if *apply {
		mode = "apply"
	}
	fmt.Printf("%s: %d server-encrypted blobs, %d already under the current key, %d under a previous key, %d rewrapped\n",
		mode, report.Total, report.Current, report.Previous, report.Rewrapped)
	for _, h := range report.Failed {
		fmt.Printf("FAILED (no configured key opens its DEK): %s\n", h)
	}
	for _, h := range report.Changed {
		fmt.Printf("CHANGED during the run, not rewrapped (run again): %s\n", h)
	}
	if err != nil {
		log.Fatalf("stopped early: %v", err)
	}
	if len(report.Failed) > 0 || len(report.Changed) > 0 {
		os.Exit(1)
	}
}
