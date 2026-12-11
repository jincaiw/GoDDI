package main

import (
	"fmt"

	"github.com/jincaiw/GoDDI/internal/config"
)

func main() {
	cfg, err := config.LoadFromYAML("/tmp/cfgtest/a.yaml")
	if err != nil {
		fmt.Println("load error:", err)
		return
	}
	fmt.Printf("author=%v replication=%v token=%q source=%q\n",
		cfg.Cluster.IsConfigAuthor(), cfg.Cluster.ConfigReplication,
		cfg.Cluster.ConfigReplicationToken, cfg.Cluster.ConfigReplicationSource)
}
