package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/store"
)

var keyedProviders = func() map[string]struct{} {
	out := make(map[string]struct{})
	for _, name := range provider.KeyedProviders() {
		out[name] = struct{}{}
	}
	return out
}()

func runKeys(dbPath string, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: trellisctl keys <list|add|enable|disable|remove>")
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
		provider := ""
		if len(rest) > 1 {
			return fmt.Errorf("usage: trellisctl keys list [provider]")
		}
		if len(rest) == 1 {
			provider = rest[0]
		}
		records, err := st.ListKeys(provider)
		if err != nil {
			return err
		}
		if len(records) == 0 {
			_, _ = fmt.Fprintln(os.Stdout, "no keys")
			return nil
		}
		for _, r := range records {
			state := "disabled"
			if r.Active {
				state = "active"
			}
			cooldown := "-"
			if !r.CooldownUntil.IsZero() {
				cooldown = r.CooldownUntil.Format(time.RFC3339)
			}
			label := r.Label
			if label == "" {
				label = "-"
			}
			_, _ = fmt.Fprintf(os.Stdout, "%d\t%s\t%s\tlabel=%s\tfails=%d\tcooldown=%s\tupdated=%s\tkey=%s\n",
				r.ID, r.Provider, state, label, r.FailureCount, cooldown, r.UpdatedAt.Format(time.RFC3339), maskKey(r.Key))
		}
		return nil

	case "add":
		if len(rest) < 2 || len(rest) > 3 {
			return fmt.Errorf("usage: trellisctl keys add <provider> <key|-> [label]")
		}
		providerName := strings.ToLower(strings.TrimSpace(rest[0]))
		if _, ok := keyedProviders[providerName]; !ok {
			return fmt.Errorf("unknown provider %q (want %s)", providerName, strings.Join(provider.KeyedProviders(), ", "))
		}
		key := rest[1]
		if key == "-" {
			line, readErr := bufio.NewReader(os.Stdin).ReadString('\n')
			if readErr != nil && len(line) == 0 {
				return fmt.Errorf("read key from stdin: %w", readErr)
			}
			key = strings.TrimSpace(line)
		}
		label := ""
		if len(rest) == 3 {
			label = rest[2]
		}
		record, err := st.AddKey(providerName, key, label)
		if err != nil {
			if errors.Is(err, store.ErrDuplicateKey) {
				return fmt.Errorf("key already exists for %s", providerName)
			}
			return err
		}
		_, _ = fmt.Fprintf(os.Stdout, "added key %d for %s (key=%s); restart the Trellis server to apply\n",
			record.ID, record.Provider, maskKey(record.Key))
		return nil

	case "enable", "disable":
		if len(rest) != 1 {
			return fmt.Errorf("usage: trellisctl keys %s <id>", subcommand)
		}
		id, err := strconv.ParseInt(rest[0], 10, 64)
		if err != nil {
			return fmt.Errorf("invalid key id %q", rest[0])
		}
		record, err := st.SetActive(id, subcommand == "enable")
		if err != nil {
			if errors.Is(err, store.ErrKeyNotFound) {
				return fmt.Errorf("key %d not found", id)
			}
			return err
		}
		state := "disabled"
		if record.Active {
			state = "active"
		}
		_, _ = fmt.Fprintf(os.Stdout, "key %d (%s) is now %s; restart the Trellis server to apply\n",
			record.ID, record.Provider, state)
		return nil

	case "remove":
		if len(rest) != 1 {
			return fmt.Errorf("usage: trellisctl keys remove <id>")
		}
		id, err := strconv.ParseInt(rest[0], 10, 64)
		if err != nil {
			return fmt.Errorf("invalid key id %q", rest[0])
		}
		if err := st.DeleteKey(id); err != nil {
			if errors.Is(err, store.ErrKeyNotFound) {
				return fmt.Errorf("key %d not found", id)
			}
			return err
		}
		_, _ = fmt.Fprintf(os.Stdout, "removed key %d; restart the Trellis server to apply\n", id)
		return nil

	default:
		return fmt.Errorf("unknown keys subcommand %q (want list, add, enable, disable, remove)", subcommand)
	}
}

func maskKey(key string) string {
	if len(key) <= 8 {
		return "****"
	}
	return key[:4] + "..." + key[len(key)-4:]
}
