package db

import (
	"fmt"
	"os"
	"path/filepath"

	"phaethon/config"
	"phaethon/util"
)

// ImportBootstrapSubscriptions seeds the default subscriptions from
// identity/subscription.json on first start. It is a no-op when the file is
// absent or the database already has subscriptions: local state always wins.
func ImportBootstrapSubscriptions(identityDir string) error {
	if identityDir == "" {
		return nil
	}
	existing, err := ListSubscriptions()
	if err != nil {
		return fmt.Errorf("list subscriptions: %w", err)
	}
	if len(existing) > 0 {
		return nil
	}
	path := filepath.Join(identityDir, config.BootstrapSubscriptionsFilename)
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	subs, err := config.ParseBootstrapSubscriptions(raw)
	if err != nil {
		return err
	}
	for _, s := range subs {
		if err := PutSubscription(s); err != nil {
			return fmt.Errorf("保存默认订阅 %s: %w", s.Name, err)
		}
	}
	util.LogModuleInfo("system", "imported %d default subscription(s) from identity/%s",
		len(subs), config.BootstrapSubscriptionsFilename)
	return nil
}
