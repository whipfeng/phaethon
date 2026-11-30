// 离线修复代理组成员（机器上无实例持锁时使用）
package main

import (
	"fmt"
	"os"

	"phaethon/db"
)

func main() {
	dbPath := os.Args[1]
	if err := db.Init(dbPath); err != nil {
		panic("db init: " + err.Error())
	}
	fix := map[string][]string{"Company": {"MGMS_HT"}, "MGMS_NET": {"MGMS_TJ"}}
	for name, members := range fix {
		g, err := db.GetProxyGroup(name)
		if err != nil || g == nil {
			fmt.Println(name, "不存在，跳过")
			continue
		}
		g.ManualProxies = members
		if err := db.PutProxyGroup(g); err != nil {
			panic(fmt.Sprintf("put %s: %v", name, err))
		}
		ng, _ := db.GetProxyGroup(name)
		fmt.Printf("%s -> %v (校验回读: %v)\n", name, members, ng.ManualProxies)
	}
}
