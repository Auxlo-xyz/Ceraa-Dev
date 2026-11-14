# wamigrate

Carries a WhatsApp session from the old sqlite store into the current
bbolt store, so an already-paired device keeps its identity instead of
re-linking.

## Usage

    go run ./cmd/wamigrate -sqlite /path/whatsapp.db -bolt /path/whatsapp.db.bolt

- Stop the daemon first: neither store may be open while the migration
  writes, and the new file is only swapped in while the bot is down.
- The sqlite file is opened read-only and never modified.
- The tool refuses a bolt file that already holds a device; pass -force
  to overwrite anyway.
- Back up both files before swapping anything in.

After the migration, start the daemon with run_ceraa.sh.
