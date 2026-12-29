package main

import (
	"database/sql"
	"fmt"
	"os"

	"github.com/jincaiw/GoDDI/internal/dhcp/server6"
	_ "modernc.org/sqlite"
)

func main() {
	control, err := sql.Open("sqlite", os.Args[1])
	if err != nil {
		panic(err)
	}
	dp, err := sql.Open("sqlite", os.Args[2])
	if err != nil {
		panic(err)
	}
	rows, err := control.Query(`SELECT id, kind, start_ip, end_ip, delegated_prefix_length, enabled FROM dhcp_v6_pools`)
	if err != nil {
		panic(err)
	}
	for rows.Next() {
		var id, kind, start, end string
		var del sql.NullInt64
		var enabled int
		if err := rows.Scan(&id, &kind, &start, &end, &del, &enabled); err != nil {
			panic(err)
		}
		fmt.Printf("pool row id=%s kind=%s start=%s end=%s del=%v enabled=%d\n", id, kind, start, end, del, enabled)
	}
	rows.Close()
	rows2, err := dp.Query(`SELECT id,address,prefix_len,status FROM dhcp_v6_bindings`)
	if err != nil {
		panic(err)
	}
	for rows2.Next() {
		var id, addr, status string
		var plen int
		if err := rows2.Scan(&id, &addr, &plen, &status); err != nil {
			panic(err)
		}
		fmt.Printf("binding row id=%s addr=%s plen=%d status=%s\n", id, addr, plen, status)
	}
	rows2.Close()

	s, err := server6.NewSQLStore(control, dp)
	if err != nil {
		panic(err)
	}
	a, err := s.NextAddress([]byte{1, 2, 3}, [4]byte{0, 0, 0, 7}, nil)
	fmt.Printf("address=%v err=%v\n", a, err)
	p, err := s.NextPrefix([]byte{1, 2, 3}, [4]byte{0, 0, 0, 7}, nil)
	fmt.Printf("prefix=%v err=%v\n", p, err)
}
