package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"

	"github.com/kkdai/linebot-namecard-go/internal/config"
	"github.com/kkdai/linebot-namecard-go/internal/storage"
)

func runMigration(
	ctx context.Context,
	primary storage.CardStore,
	legacy storage.LegacyCardReader,
	targetUserID string,
	dryRun bool,
	out io.Writer,
) (*storage.BatchMigrationReport, error) {
	mode := "DRY-RUN"
	if !dryRun {
		mode = "APPLY"
	}
	fmt.Fprintf(out, "Starting RTDB -> Firestore migration (mode=%s)\n", mode)

	report, err := storage.MigrateAllFromRTDB(ctx, primary, legacy, targetUserID, dryRun, nil)
	if err != nil {
		return report, err
	}

	for _, u := range report.UserResults {
		if u.AlreadyMigrated {
			fmt.Fprintf(out, "  user=%s: already migrated (rtdb_cards=%d)\n", u.UserID, u.RTDBCards)
			continue
		}
		action := "would backfill"
		if !dryRun {
			action = "backfilled"
		}
		fmt.Fprintf(out, "  user=%s: rtdb=%d existing_fs=%d %s=%d skipped=%d marked=%v\n",
			u.UserID, u.RTDBCards, u.ExistingCards, action, u.BackfilledCards, u.SkippedCards, u.MarkedMigrated)
	}

	fmt.Fprintf(out, "Summary (mode=%s): users_scanned=%d already_migrated=%d migrated=%d rtdb_cards=%d backfilled=%d skipped=%d\n",
		mode,
		report.UsersScanned,
		report.UsersAlreadyMigrated,
		report.UsersMigrated,
		report.TotalRTDBCards,
		report.TotalBackfilled,
		report.TotalSkipped,
	)
	return report, nil
}

func main() {
	dryRunFlag := flag.Bool("dry-run", true, "list migration statistics without writing to Firestore (default true)")
	applyFlag := flag.Bool("apply", false, "apply migration to Firestore (never modifies or deletes RTDB)")
	userFlag := flag.String("user", "", "optional single userID to migrate (default: all users in RTDB)")
	flag.Parse()

	dryRun := *dryRunFlag
	if *applyFlag {
		dryRun = false
	}

	cfg := &config.Config{
		ProjectID:           os.Getenv("PROJECT_ID"),
		FirebaseURL:         os.Getenv("FIREBASE_URL"),
		FirestoreDatabaseID: os.Getenv("FIRESTORE_DATABASE_ID"),
		CredentialsJSON:     os.Getenv("GOOGLE_APPLICATION_CREDENTIALS_JSON"),
	}
	if cfg.ProjectID == "" {
		log.Fatal("PROJECT_ID environment variable is required")
	}
	if cfg.FirebaseURL == "" {
		log.Fatal("FIREBASE_URL environment variable is required to read legacy RTDB data")
	}

	ctx := context.Background()
	fsClient, rtdbClient, _, err := storage.InitCloudClients(ctx, cfg)
	if err != nil {
		log.Fatalf("Failed to initialize cloud clients: %v", err)
	}
	if fsClient != nil {
		defer func() {
			if err := fsClient.Close(); err != nil {
				log.Printf("Failed to close Firestore client: %v", err)
			}
		}()
	}
	if rtdbClient == nil {
		log.Fatal("Failed to initialize Firebase RTDB client (check FIREBASE_URL and credentials)")
	}

	primary := storage.NewFirestoreCardStore(fsClient)
	legacy := storage.NewRTDBCardReader(rtdbClient)

	if _, err := runMigration(ctx, primary, legacy, *userFlag, dryRun, os.Stdout); err != nil {
		log.Fatalf("Migration failed: %v", err)
	}
}
