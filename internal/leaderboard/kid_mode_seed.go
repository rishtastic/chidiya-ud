package leaderboard

import "database/sql"

func seedKidMode(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS item_presets (name TEXT PRIMARY KEY)`); err != nil {
		return err
	}
	marker, err := tx.Exec(`INSERT OR IGNORE INTO item_presets(name) VALUES ('kid-starter')`)
	if err != nil {
		return err
	}
	added, err := marker.RowsAffected()
	if err != nil || added == 0 {
		return err
	}

	for _, item := range []seedItem{
		{Name: "airplane", Spoken: "एयरप्लेन", CanFly: true},
		{Name: "pigeon", Spoken: "पिजन", CanFly: true},
		{Name: "dog", Spoken: "डॉग"},
		{Name: "cat", Spoken: "कैट"},
	} {
		if _, err := tx.Exec(`
			INSERT INTO items(language, name, spoken, can_fly, kid_mode, sort_order, updated_at)
			SELECT 'english', ?, ?, ?, 1, (SELECT COALESCE(MAX(sort_order), -1) + 1 FROM items), 0
			WHERE NOT EXISTS (SELECT 1 FROM items WHERE language = 'english' AND LOWER(name) = ?)
		`, item.Name, item.Spoken, item.CanFly, item.Name); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`
		UPDATE items SET kid_mode = 1 WHERE language = 'english' AND LOWER(name) IN (
			'crow', 'eagle', 'sparrow', 'pigeon', 'kite', 'rocket', 'airplane', 'balloon',
			'dog', 'cat', 'panda', 'car', 'bus', 'train', 'ball', 'book'
		)
	`); err != nil {
		return err
	}
	return tx.Commit()
}
