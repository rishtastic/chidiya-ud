package leaderboard_test

import (
	"net/http"
	"testing"
)

func TestKidModeScoreIsolation(t *testing.T) {
	handler, db := newTestServerWithDB(t)
	if _, err := db.Exec(`INSERT INTO scores(player, score, created_at) VALUES ('Classic player', 50, 1)`); err != nil {
		t.Fatal(err)
	}
	session := decodeSite[struct{ SessionID string }](t, siteRequest(t, handler, http.MethodPost, apiPrefix+"/sessions", map[string]string{"player": "Kid player", "mode": "kid"}, nil, ""), http.StatusCreated)
	rank := decodeSite[struct {
		Rank           int
		IsUniqueLeader bool
		Above          *struct{}
		Below          *struct{}
	}](t, siteRequest(t, handler, http.MethodPost, apiPrefix+"/scores", map[string]any{"sessionId": session.SessionID, "score": 5, "durationMs": 10000}, nil, ""), http.StatusCreated)
	if rank.Rank != 1 || !rank.IsUniqueLeader || rank.Above != nil || rank.Below != nil {
		t.Fatalf("Kid Mode rank included another mode: %+v", rank)
	}
	for _, route := range []string{"/scores", "/scores/all"} {
		for _, check := range []struct{ mode, player string }{{"", "Classic player"}, {"kid", "Kid player"}} {
			list := decodeSite[struct{ Scores []struct{ Player string } }](t, siteRequest(t, handler, http.MethodGet, apiPrefix+route+"?mode="+check.mode, nil, nil, ""), http.StatusOK)
			if len(list.Scores) != 1 || list.Scores[0].Player != check.player {
				t.Fatalf("%s mode=%q: got %+v", route, check.mode, list.Scores)
			}
		}
	}
}

func TestKidModeUsesOnlyPublishedOptInItems(t *testing.T) {
	handler, db := newTestServerWithDB(t)
	readKidItems := func() seededItems {
		return decodeSite[seededItems](t, siteRequest(t, handler, http.MethodGet, apiPrefix+"/items?mode=kid", nil, nil, ""), http.StatusOK)
	}
	if len(readKidItems().Items) != 0 {
		t.Fatal("Kid Mode should start empty")
	}
	if _, err := db.Exec(`UPDATE items SET kid_mode = 1, active = (id = 1) WHERE id IN (1, 2)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE items SET kid_mode = 1 WHERE language = 'hindi'`); err != nil {
		t.Fatal(err)
	}
	items := readKidItems().Items
	if len(items) != 1 || items[0].Language != "english" {
		t.Fatal("Kid Mode should return only live, opted-in English items")
	}
}
