package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// BootstrapSubscriptionsFilename is the identity-dir file carrying the default
// subscriptions of an onboarding bundle. It is read only on first start (when
// the database has no subscriptions).
const BootstrapSubscriptionsFilename = "subscription.json"

const bootstrapSubscriptionDefaultInterval = 3600

// ParseBootstrapSubscriptions decodes and validates the onboarding default
// subscription list. Any invalid entry rejects the whole file so a bundle
// cannot silently lose subscriptions.
func ParseBootstrapSubscriptions(raw []byte) ([]*Subscription, error) {
	var subs []*Subscription
	if err := json.Unmarshal(raw, &subs); err != nil {
		return nil, fmt.Errorf("parse %s: %w", BootstrapSubscriptionsFilename, err)
	}
	if len(subs) == 0 {
		return nil, fmt.Errorf("%s 为空", BootstrapSubscriptionsFilename)
	}
	seen := make(map[string]bool, len(subs))
	out := make([]*Subscription, 0, len(subs))
	for i, s := range subs {
		if s == nil {
			return nil, fmt.Errorf("subscription[%d] 为空", i)
		}
		name := strings.TrimSpace(s.Name)
		if name == "" {
			return nil, fmt.Errorf("subscription[%d] 缺少 name", i)
		}
		if seen[name] {
			return nil, fmt.Errorf("subscription 名称 %q 重复", name)
		}
		seen[name] = true
		u := strings.TrimSpace(s.URL)
		if !validBootstrapSubscriptionURL(u) {
			return nil, fmt.Errorf("subscription %s 的 url 必须是 http(s)://（得到 %q）", name, u)
		}
		interval := bootstrapSubscriptionDefaultInterval
		if s.Interval != nil && *s.Interval > 0 {
			interval = *s.Interval
		}
		out = append(out, &Subscription{
			Name:      name,
			Enabled:   s.Enabled,
			URL:       u,
			Interval:  &interval,
			Overrides: s.Overrides,
		})
	}
	return out, nil
}

func validBootstrapSubscriptionURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}
