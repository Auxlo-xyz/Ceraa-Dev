// Command wamigrate copies a pre-bbolt (sqlite) ceraa WhatsApp session
// store into the bbolt store the current binary uses, so an existing
// device keeps its identity instead of having to re-pair.
//
// Stop the daemon first: the bot must not hold either store open while
// the migration runs and the new file is swapped in.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"ceraa/internal/whatsapp"
)

func main() {
	sqlitePath := flag.String("sqlite", "", "path to the old whatsapp.db (sqlite)")
	boltPath := flag.String("bolt", "", "path to the whatsapp.db.bolt store file")
	force := flag.Bool("force", false, "overwrite a bolt store that already holds a device")
	flag.Parse()
	if *sqlitePath == "" || *boltPath == "" {
		fmt.Fprintln(os.Stderr, "usage: wamigrate -sqlite <old whatsapp.db> -bolt <whatsapp.db.bolt> [-force]")
		os.Exit(2)
	}
	stats, err := whatsapp.MigrateSQLiteToBolt(context.Background(), *sqlitePath, *boltPath, *force)
	if err != nil {
		fmt.Fprintln(os.Stderr, "wamigrate:", err)
		os.Exit(1)
	}
	fmt.Printf("migrated: devices=%d identities=%d sessions=%d prekeys=%d senderkeys=%d contacts=%d "+
		"msgsecrets=%d privacytokens=%d lidmappings=%d appstatekeys=%d appstateversions=%d mutationmacs=%d\n",
		stats.Devices, stats.Identities, stats.Sessions, stats.PreKeys, stats.SenderKeys, stats.Contacts,
		stats.MsgSecrets, stats.PrivacyTokens, stats.LIDMappings, stats.AppStateKeys, stats.AppStateVersions, stats.MutationMACs)
}
