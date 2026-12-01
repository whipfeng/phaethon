// 本地复现：种子 MGMS_HT 代理 + 空 Company 组
package main

import (
	"fmt"
	"os"

	"phaethon/config"
	"phaethon/db"
)

func b(v bool) *bool     { return &v }
func s(v string) *string { return &v }

func main() {
	if err := db.Init(os.Args[1]); err != nil {
		panic(err)
	}
	p := &config.Proxy{
		Name: "MGMS_HT", Type: "H_TUNNEL", Password: "REDACTED-ROTATE-ME",
		P2P: b(true), Enabled: b(true), UDP: b(false),
	}
	if err := db.PutProxy(p); err != nil {
		panic(err)
	}
	g := &config.ProxyGroup{Name: "Company", Type: "select", Enabled: b(true), ManualProxies: nil}
	if err := db.PutProxyGroup(g); err != nil {
		panic(err)
	}
	gg, _ := db.GetProxyGroup("Company")
	pp, _ := db.GetProxy("MGMS_HT")
	fmt.Println("seeded: Company manual =", gg.ManualProxies, "| MGMS_HT p2p =", *pp.P2P, "type =", pp.Type)
}
