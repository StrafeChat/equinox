package federation

import (
	"testing"
	"time"
)

func TestCommandTicketVouchesForOneUse(t *testing.T) {
	s := testSigner(t)
	pub := s.PublicKeyBase64()
	now := time.Unix(1_800_000_000, 0)
	room := RoomRef{OriginRoomID: "7", OriginDomain: "a.example"}
	ticket := s.commandTicket(room, "1@bot.example", "2@home.example", "tag add", 1, now)
	valid := func(room RoomRef, bot, user, name string, kind int, at time.Time) bool {
		return validCommandTicket(ticket, pub, room, bot, user, name, kind, at)
	}
	if !valid(room, "1@bot.example", "2@home.example", "tag add", 1, now.Add(time.Minute)) {
		t.Fatal("the use it was made for was refused")
	}
	for what, ok := range map[string]bool{
		"room":    valid(RoomRef{OriginRoomID: "8", OriginDomain: "a.example"}, "1@bot.example", "2@home.example", "tag add", 1, now),
		"bot":     valid(room, "9@bot.example", "2@home.example", "tag add", 1, now),
		"person":  valid(room, "1@bot.example", "3@home.example", "tag add", 1, now),
		"command": valid(room, "1@bot.example", "2@home.example", "tag", 1, now),
		"type":    valid(room, "1@bot.example", "2@home.example", "tag add", 2, now),
		"late":    valid(room, "1@bot.example", "2@home.example", "tag add", 1, now.Add(time.Hour)),
		"garbage": validCommandTicket("x", pub, room, "1@bot.example", "2@home.example", "tag add", 1, now),
	} {
		if ok {
			t.Errorf("another %s was accepted", what)
		}
	}
}
