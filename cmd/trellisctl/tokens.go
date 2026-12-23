package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/jveko/trellis/internal/store"
)

func runTokens(dbPath string, defaultRPM, defaultDaily int, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: trellisctl tokens <list|add|enable|disable|remove>")
	}
	if args[0] == "-h" || args[0] == "--help" {
		_, _ = fmt.Fprintln(os.Stdout, "usage: trellisctl tokens <list|add|enable|disable|remove>")
		return nil
	}
	subcommand := args[0]
	rest := args[1:]

	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	switch subcommand {
	case "list":
		if len(rest) != 0 {
			return fmt.Errorf("usage: trellisctl tokens list")
		}
		records, err := st.ListTokens()
		if err != nil {
			return err
		}
		if len(records) == 0 {
			_, _ = fmt.Fprintln(os.Stdout, "no tokens")
			return nil
		}
		for _, r := range records {
			state := "disabled"
			if r.Active {
				state = "active"
			}
			rpm := r.RPMLimit
			if rpm <= 0 {
				rpm = defaultRPM
			}
			daily := r.DailyLimit
			if daily <= 0 {
				daily = defaultDaily
			}
			lastUsed := "-"
			if !r.LastUsedAt.IsZero() {
				lastUsed = r.LastUsedAt.Format(time.RFC3339)
			}
			_, _ = fmt.Fprintf(os.Stdout, "%d\t%s\tname=%s\trole=%s\trpm=%d\tdaily=%d\tlast_used=%s\ttoken=%s\n",
				r.ID, state, r.Name, r.Role, rpm, daily, lastUsed, maskKey(r.Token))
		}
		return nil

	case "add":
		fs := flag.NewFlagSet("tokens add", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		admin := fs.Bool("admin", false, "grant admin access (manage keys and tokens)")
		rpm := fs.Int("rpm", 0, "per-minute limit (0 uses server default)")
		daily := fs.Int("daily", 0, "per-day limit (0 uses server default, 0 = unlimited)")
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: trellisctl tokens add [--admin] [-rpm N] [-daily N] <name>")
		}
		if *rpm < 0 || *daily < 0 {
			return fmt.Errorf("limits must not be negative")
		}
		role := store.TokenRoleStandard
		if *admin {
			role = store.TokenRoleAdmin
		}
		record, err := st.CreateTokenWithRole(fs.Arg(0), role, *rpm, *daily)
		if err != nil {
			if errors.Is(err, store.ErrTokenDuplicate) {
				return fmt.Errorf("token value already exists")
			}
			return err
		}
		_, _ = fmt.Fprintf(os.Stdout, "created token %d (%s) role=%s\nrpm=%d daily=%d\n%s\nStore this token now; it will not be shown again in full. New tokens are usable on first presentation without a restart.\n",
			record.ID, record.Name, record.Role, record.RPMLimit, record.DailyLimit, record.Token)
		return nil

	case "enable", "disable":
		if len(rest) != 1 {
			return fmt.Errorf("usage: trellisctl tokens %s <id>", subcommand)
		}
		id, err := strconv.ParseInt(rest[0], 10, 64)
		if err != nil {
			return fmt.Errorf("invalid token id %q", rest[0])
		}
		record, err := st.SetTokenActive(id, subcommand == "enable")
		if err != nil {
			if errors.Is(err, store.ErrTokenNotFound) {
				return fmt.Errorf("token %d not found", id)
			}
			if errors.Is(err, store.ErrEnvManagedToken) {
				return fmt.Errorf("token %d is env-managed; change or remove TRELLIS_ADMIN_TOKEN to %s it", id, subcommand)
			}
			if errors.Is(err, store.ErrLastAdminToken) {
				return fmt.Errorf("cannot %s the last active admin token; create another admin token first", subcommand)
			}
			return err
		}
		state := "disabled"
		if record.Active {
			state = "active"
		}
		_, _ = fmt.Fprintf(os.Stdout, "token %d (%s) is now %s; restart the Trellis server to apply\n", record.ID, record.Name, state)
		return nil

	case "remove":
		if len(rest) != 1 {
			return fmt.Errorf("usage: trellisctl tokens remove <id>")
		}
		id, err := strconv.ParseInt(rest[0], 10, 64)
		if err != nil {
			return fmt.Errorf("invalid token id %q", rest[0])
		}
		if err := st.DeleteToken(id); err != nil {
			if errors.Is(err, store.ErrTokenNotFound) {
				return fmt.Errorf("token %d not found", id)
			}
			if errors.Is(err, store.ErrEnvManagedToken) {
				return fmt.Errorf("token %d is env-managed; change or remove TRELLIS_ADMIN_TOKEN to remove it", id)
			}
			if errors.Is(err, store.ErrLastAdminToken) {
				return fmt.Errorf("cannot remove the last active admin token; create another admin token first")
			}
			return err
		}
		_, _ = fmt.Fprintf(os.Stdout, "removed token %d; restart the Trellis server to apply\n", id)
		return nil

	default:
		return fmt.Errorf("unknown tokens subcommand %q (want list, add, enable, disable, remove)", subcommand)
	}
}
