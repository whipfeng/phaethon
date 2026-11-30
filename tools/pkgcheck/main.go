package main

import (
	"fmt"
	"os"

	"phaethon/db"
)

func main() {
	if err := db.Init(os.Args[1]); err != nil {
		panic(err)
	}
	pkgs, err := db.ListPackages()
	if err != nil {
		panic(err)
	}
	for _, p := range pkgs {
		path := "data/packages/" + p.ID + ".pkg"
		_, statErr := os.Stat(path)
		exists := statErr == nil
		fmt.Printf("%s %-14s %-8s/%-6s db记录=有 文件=%v\n", p.ID[:12], p.Version, p.Platform, p.Arch, exists)
	}
}
