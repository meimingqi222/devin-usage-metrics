// Command probe-trae-db is a read-only feasibility probe: it lists tables and
// samples rows from Trae CN's local ai-agent database to see whether usage
// fields (tokens, model, timestamps) are available. It writes nothing.
// Sampled rows can contain private conversation content: treat the output as
// sensitive and do not share it.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/meimingqi222/devin-usage-metrics/internal/sqlite"
)

func trunc(v any, n int) string {
	s := fmt.Sprintf("%v", v)
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	path := filepath.Join(os.Getenv("APPDATA"), "Trae CN", "ModularData", "ai-agent", "database.db")
	if len(os.Args) > 1 {
		path = os.Args[1]
	}
	db, err := sqlite.Open(ctx, path, sqlite.OpenOptions{ReadOnly: true})
	if err != nil {
		fmt.Println("open error:", err)
		os.Exit(1)
	}
	defer db.Close()

	tables, err := db.Query(ctx, `SELECT name FROM sqlite_master WHERE type='table' ORDER BY name`)
	if err != nil {
		fmt.Println("list tables error:", err)
		os.Exit(1)
	}
	fmt.Printf("== %s ==\ntables (%d):\n", path, len(tables.Values))
	var names []string
	for _, r := range tables.Values {
		names = append(names, trunc(r[0], 80))
	}
	fmt.Println(strings.Join(names, ", "))

	for _, name := range names {
		cnt, err := db.Query(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM "%s"`, name))
		if err != nil {
			fmt.Printf("\n-- %s: count error: %v\n", name, err)
			continue
		}
		fmt.Printf("\n-- %s (rows=%v)\n", name, trunc(cnt.Values[0][0], 20))
		schema, err := db.Query(ctx, fmt.Sprintf(`SELECT sql FROM sqlite_master WHERE name='%s'`, name))
		if err == nil && len(schema.Values) > 0 {
			fmt.Println("schema:", trunc(schema.Values[0][0], 600))
		}
		sample, err := db.Query(ctx, fmt.Sprintf(`SELECT * FROM "%s" ORDER BY rowid DESC LIMIT 2`, name))
		if err != nil {
			fmt.Println("sample error:", err)
			continue
		}
		fmt.Println("columns:", strings.Join(sample.Columns, " | "))
		for _, row := range sample.Values {
			var cells []string
			for i, c := range sample.Columns {
				cells = append(cells, c+"="+trunc(row[i], 200))
			}
			fmt.Println("row:", strings.Join(cells, " ; "))
		}
	}
}
