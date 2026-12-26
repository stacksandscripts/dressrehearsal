package copier

import (
	"fmt"
	"path/filepath"
	"strings"
)

// Tables lists the tables that have at least one row, in each of the given
// SQLite databases under root. Nothing else may be using them.
func Tables(root string, databases []string) (map[string][]string, error) {
	all := map[string][]string{}
	for _, name := range databases {
		path := filepath.Join(root, name)
		if !exists(path) {
			continue // whoever compares the lists will see that its tables are gone
		}
		tables, err := tablesWithRows(path)
		if err != nil {
			return nil, fmt.Errorf("couldn't read the tables in %s: %w", name, err)
		}
		all[name] = tables
	}
	return all, nil
}

func tablesWithRows(path string) ([]string, error) {
	db, err := open(path, "mode=rw")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	// Virtual tables may need extensions that only the app has. What they hold
	// is also in ordinary tables.
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table'
		AND name NOT LIKE 'sqlite\_%' ESCAPE '\' AND sql NOT LIKE 'CREATE VIRTUAL%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var names, filled []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for _, name := range names {
		var any bool
		quoted := `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
		if err := db.QueryRow("SELECT EXISTS (SELECT 1 FROM " + quoted + ")").Scan(&any); err != nil {
			return nil, err
		}
		if any {
			filled = append(filled, name)
		}
	}
	return filled, nil
}
