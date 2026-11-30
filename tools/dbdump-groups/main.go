// 离线读取指定 phaethon DB 的代理组（机器上无实例持锁时使用）
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"phaethon/db"
)

func main() {
	dbPath := os.Args[1]
	if err := db.Init(dbPath); err != nil {
		panic("db init: " + err.Error())
	}
	groups, err := db.ListProxyGroups()
	if err != nil {
		panic("list: " + err.Error())
	}
	for _, g := range groups {
		b, _ := json.Marshal(struct {
			Name          string   `json:"name"`
			Type          string   `json:"type"`
			Enabled       *bool    `json:"enabled"`
			ManualProxies []string `json:"manualProxies"`
			Sub           string   `json:"subscription"`
			Active        string   `json:"active"`
			Inner         []string `json:"inner"`
		}{g.Name, g.Type, g.Enabled, g.ManualProxies, g.Subscription, g.ActiveMember, g.Proxies})
		fmt.Println(string(b))
	}
}
