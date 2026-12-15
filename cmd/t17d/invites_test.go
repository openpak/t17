package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"testing"
)

// A fake socket, so a push can be captured without a network.
func fakeConn() (*conn, *bytes.Buffer) {
	var out bytes.Buffer
	rw := bufio.NewReadWriter(bufio.NewReader(&bytes.Buffer{}), bufio.NewWriter(&out))

	return &conn{rw: rw}, &out
}

// frames pulls the text payloads out of what was written, so a test reads JSON rather than websocket
// framing.
func frames(t *testing.T, out *bytes.Buffer) []map[string]any {
	t.Helper()
	var got []map[string]any
	b := out.Bytes()
	for len(b) > 2 {
		n := int(b[1] & 0x7f)
		h := 2
		switch n {
		case 126:
			n = int(b[2])<<8 | int(b[3])
			h = 4
		case 127:
			t.Fatal("unexpected huge frame")
		}
		if len(b) < h+n {
			break
		}
		var m map[string]any
		if err := json.Unmarshal(b[h:h+n], &m); err != nil {
			t.Fatalf("frame is not JSON: %v (%q)", err, b[h:h+n])
		}
		got = append(got, m)
		b = b[h+n:]
	}

	return got
}

// The whole point of the store: an invite sent by one player has to reach the other one's socket as
// message 2007, appear in their list-invites, and resolve to the SAME session with both players in
// it. None of that can work from per-connection state.
func TestInviteReachesTheOtherPlayer(t *testing.T) {
	s := &server{}
	s.names.set("host1", "tobagin#7016")
	s.names.set("guest2", "Leia#8667")
	host := &client{s: s, token: "t17-host1-x"}
	guest := &client{s: s, token: "t17-guest2-y"}

	guestConn, guestOut := fakeConn()
	s.conns.add("guest2", guestConn)
	hostConn, _ := fakeConn()
	s.conns.add("host1", hostConn)

	created, _ := host.createSession(map[string]any{"type": "group", "maxPlayers": 4.0})["id"].(string)
	if created == "" {
		t.Fatal("no session id")
	}

	host.sendInvite(map[string]any{"sessionId": created, "inviteeId": "guest2"})

	// 1. the invitee's socket was pushed message 2007
	var pushed map[string]any
	for _, f := range frames(t, guestOut) {
		body, _ := f["body"].(map[string]any)
		if f["action"] == "message" && body != nil {
			if n, _ := body["messageType"].(float64); int(n) == msgInviteReceived {
				pushed = body
			}
		}
	}
	if pushed == nil {
		t.Fatal("the invitee was never pushed message 2007")
	}
	if pushed["messageSystemId"] != sessionSystemID {
		t.Errorf("messageSystemId = %v, want %q (a string)", pushed["messageSystemId"], sessionSystemID)
	}
	inner, ok := pushed["message"].(map[string]any)
	if !ok {
		t.Fatal("the push has no inner `message` — the client refuses that")
	}
	// The inviter is a whole player: the client runs it through its player parser and drops the
	// invite when that fails, which is what a bare id did.
	inviter, _ := inner["inviter"].(map[string]any)
	if inner["sessionId"] != created || inviter["globalPlayerId"] != "host1" || inviter["displayName"] != "tobagin#7016" {
		t.Errorf("push payload wrong: %#v", inner)
	}

	// 2. it shows up in their invite list
	list := guest.listInvites()
	if len(list) != 1 {
		t.Fatalf("guest sees %d invites, want 1", len(list))
	}
	if listed, _ := list[0].(map[string]any)["inviter"].(map[string]any); listed["globalPlayerId"] != "host1" {
		t.Errorf("listed inviter is not a player: %#v", list[0])
	}

	// 3. accepting resolves to the same session, with both players
	status, acceptBody := guest.acceptInvite(map[string]any{"sessionId": created})
	if status != 200 {
		t.Fatalf("accept-invite status = %d, want 200", status)
	}
	sess, _ := acceptBody["session"].(map[string]any)
	if sess == nil {
		t.Fatal("accept-invite returned no session")
	}
	if sess["id"] != created {
		t.Errorf("accepted session id = %v, want %v", sess["id"], created)
	}
	players, _ := sess["players"].([]any)
	if len(players) != 2 {
		t.Fatalf("session has %d players after accept, want 2: %#v", len(players), players)
	}
	// and the invite is consumed
	if len(guest.listInvites()) != 0 {
		t.Error("the invite is still listed after being accepted")
	}
}

// The client names its Photon room after the session id, so two sessions from the same player must
// not share one: the second attempt would rejoin the first attempt's dead Fusion room.
func TestSessionIDsAreUniquePerSession(t *testing.T) {
	s := &server{}
	c := &client{s: s, token: "t17-host1-x"}
	first, _ := c.createSession(map[string]any{"type": "group"})["id"].(string)
	second, _ := c.createSession(map[string]any{"type": "group"})["id"].(string)
	if first == "" || second == "" {
		t.Fatal("no session id")
	}
	if first == second {
		t.Errorf("two sessions share the id %q — the second joins the first's Photon room", first)
	}
	if s.sessions.get(first) == nil || s.sessions.get(second) == nil {
		t.Error("both sessions should be retrievable")
	}
}

// A joiner announces itself to the host with /messaging/send and waits for the answer. The host must
// receive exactly what was sent -- the game's own system id and type, and `message` still a string --
// and the sender must not get its own message back.
func TestGameMessageIsRelayedVerbatim(t *testing.T) {
	s := &server{}
	guest := &client{s: s, token: "t17-guest2-y"}
	hostConn, hostOut := fakeConn()
	s.conns.add("host1", hostConn)
	guestConn, guestOut := fakeConn()
	s.conns.add("guest2", guestConn)

	const message = `{"m_t17SenderId":"guest2","m_sessionId":"s-host1-abc"}`
	status, _ := guest.relay(map[string]any{
		"message": message, "messageProtocolVersion": "1.0.0", "messageSystemId": "XPSM",
		"messageType": 1.0, "to": map[string]any{"globalPlayerId": "host1"},
	})
	if status != 200 {
		t.Fatalf("relay status = %d, want 200", status)
	}

	got := frames(t, hostOut)
	if len(got) != 1 || got[0]["action"] != "message" {
		t.Fatalf("host received %#v, want one message frame", got)
	}
	body, _ := got[0]["body"].(map[string]any)
	if body["message"] != message || body["messageSystemId"] != "XPSM" || body["messageType"] != 1.0 ||
		body["messageProtocolVersion"] != "1.0.0" || body["from"] != "guest2" {
		t.Errorf("relayed body changed: %#v", body)
	}
	if n := len(frames(t, guestOut)); n != 0 {
		t.Errorf("the sender received %d frame(s) of its own message", n)
	}
}

func callRoute(t *testing.T, s *server, tok, action string, reqBody map[string]any) (int, map[string]any) {
	t.Helper()
	frame, err := json.Marshal(map[string]any{
		"action":  action,
		"headers": map[string]any{"request-id": 1},
		"body":    reqBody,
	})
	if err != nil {
		t.Fatal(err)
	}
	out := s.reply(frame, tok)
	if out == nil {
		t.Fatalf("%s returned nil", action)
	}
	var env struct {
		StatusCode int            `json:"statusCode"`
		Body       map[string]any `json:"body"`
	}
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatalf("%s: %v (%s)", action, err, out)
	}
	return env.StatusCode, env.Body
}

func TestSessionOwnerEnforcementOnUpdateAndClose(t *testing.T) {
	s := &server{}
	hostTok := "t17-host1-x"
	guestTok := "t17-guest2-y"
	hostConn, hostOut := fakeConn()
	guestConn, guestOut := fakeConn()
	s.conns.add("host1", hostConn)
	s.conns.add("guest2", guestConn)

	_, createdBody := callRoute(t, s, hostTok, "/sessions/create", map[string]any{"type": "game", "maxPlayers": 4, "chunk": "orig"})
	sid := createdBody["session"].(map[string]any)["id"].(string)

	// Invite and join guest so guest is a session member but not the owner.
	callRoute(t, s, hostTok, "/sessions/send-invite", map[string]any{"sessionId": sid, "inviteeId": "guest2"})
	if st, _ := callRoute(t, s, guestTok, "/sessions/accept-invite", map[string]any{"sessionId": sid}); st != 200 {
		t.Fatalf("guest accept-invite status = %d, want 200", st)
	}
	hostOut.Reset()
	guestOut.Reset()

	// Non-owner cannot update the session.
	if st, _ := callRoute(t, s, guestTok, "/sessions/update", map[string]any{"sessionId": sid, "chunk": "hijacked"}); st != 403 {
		t.Fatalf("non-owner update status = %d, want 403", st)
	}
	if got := s.sessions.get(sid); got == nil || got.Chunk != "orig" {
		t.Fatalf("session mutated by non-owner: %+v", got)
	}
	if len(frames(t, hostOut)) != 0 {
		t.Fatal("non-owner update pushed a frame to host")
	}

	// Owner can update the session.
	if st, body := callRoute(t, s, hostTok, "/sessions/update", map[string]any{"sessionId": sid, "chunk": "updated"}); st != 200 {
		t.Fatalf("owner update status = %d, want 200", st)
	} else if body["session"].(map[string]any)["chunk"] != "updated" {
		t.Fatalf("owner update response chunk = %v, want updated", body["session"])
	}

	// Non-owner cannot close the session.
	if st, _ := callRoute(t, s, guestTok, "/sessions/close", map[string]any{"sessionId": sid}); st != 403 {
		t.Fatalf("non-owner close status = %d, want 403", st)
	}
	if s.sessions.get(sid) == nil {
		t.Fatal("non-owner closed the session")
	}

	// Owner can close the session.
	if st, _ := callRoute(t, s, hostTok, "/sessions/close", map[string]any{"sessionId": sid}); st != 200 {
		t.Fatalf("owner close status = %d, want 200", st)
	}
	if s.sessions.get(sid) != nil {
		t.Fatal("owner close did not remove the session")
	}
}

func TestRelayRequiresSessionMembershipAndBlocksSESNSpoofing(t *testing.T) {
	s := &server{}
	hostTok := "t17-host1-x"
	memberTok := "t17-member2-y"
	outsiderTok := "t17-outsider3-z"
	hostConn, hostOut := fakeConn()
	memberConn, memberOut := fakeConn()
	s.conns.add("host1", hostConn)
	s.conns.add("member2", memberConn)

	_, createdBody := callRoute(t, s, hostTok, "/sessions/create", map[string]any{"type": "game"})
	sid := createdBody["session"].(map[string]any)["id"].(string)
	callRoute(t, s, hostTok, "/sessions/send-invite", map[string]any{"sessionId": sid, "inviteeId": "member2"})
	callRoute(t, s, memberTok, "/sessions/accept-invite", map[string]any{"sessionId": sid})
	hostOut.Reset()
	memberOut.Reset()

	// Non-member cannot broadcast to a sessionId.
	st, _ := callRoute(t, s, outsiderTok, "/messaging/send", map[string]any{
		"message":         "spam",
		"messageSystemId": "XPSM",
		"messageType":     1,
		"to":              map[string]any{"sessionId": sid},
	})
	if st != 403 {
		t.Fatalf("outsider session relay status = %d, want 403", st)
	}
	if len(frames(t, hostOut)) != 0 || len(frames(t, memberOut)) != 0 {
		t.Fatal("outsider relay delivered frames to session members")
	}

	// Member can broadcast to a sessionId with a game system ID.
	st, _ = callRoute(t, s, memberTok, "/messaging/send", map[string]any{
		"message":         "hello",
		"messageSystemId": "XPSM",
		"messageType":     1,
		"to":              map[string]any{"sessionId": sid},
	})
	if st != 200 {
		t.Fatalf("member session relay status = %d, want 200", st)
	}
	if len(frames(t, hostOut)) != 1 {
		t.Fatalf("host received %d frames, want 1", len(frames(t, hostOut)))
	}
	hostOut.Reset()

	// Spoofed SESN frames are rejected even from a session member or via direct globalPlayerId.
	for _, sysID := range []string{"SESN", "sesn"} {
		st, _ = callRoute(t, s, memberTok, "/messaging/send", map[string]any{
			"message":         map[string]any{"sessionId": sid},
			"messageSystemId": sysID,
			"messageType":     msgSessionClosed,
			"to":              map[string]any{"globalPlayerId": "host1"},
		})
		if st != 403 {
			t.Fatalf("spoofed %q relay status = %d, want 403", sysID, st)
		}
	}
	if len(frames(t, hostOut)) != 0 {
		t.Fatal("spoofed SESN frame was relayed to host")
	}
}

func TestInviteAcceptRequiresInviteAndWithdrawRequiresAuthorization(t *testing.T) {
	s := &server{}
	hostTok := "t17-host1-x"
	memberTok := "t17-member2-y"
	intruderTok := "t17-intruder4-w"

	_, createdBody := callRoute(t, s, hostTok, "/sessions/create", map[string]any{"type": "game"})
	sid := createdBody["session"].(map[string]any)["id"].(string)

	// Uninvited player cannot accept-invite to join a session.
	if st, _ := callRoute(t, s, intruderTok, "/sessions/accept-invite", map[string]any{"sessionId": sid}); st != 403 {
		t.Fatalf("uninvited accept-invite status = %d, want 403", st)
	}
	if got := s.sessions.get(sid); len(got.Players) != 1 {
		t.Fatalf("uninvited player joined session: %+v", got.Players)
	}

	// Host invites member2, who joins and then invites guest3.
	callRoute(t, s, hostTok, "/sessions/send-invite", map[string]any{"sessionId": sid, "inviteeId": "member2"})
	if st, _ := callRoute(t, s, memberTok, "/sessions/accept-invite", map[string]any{"sessionId": sid}); st != 200 {
		t.Fatalf("member2 accept-invite status = %d, want 200", st)
	}
	callRoute(t, s, memberTok, "/sessions/send-invite", map[string]any{"sessionId": sid, "inviteeId": "guest3"})

	// Unrelated intruder cannot withdraw member2's invite to guest3.
	if st, _ := callRoute(t, s, intruderTok, "/sessions/withdraw-invite", map[string]any{"sessionId": sid, "inviteeId": "guest3"}); st != 403 {
		t.Fatalf("intruder withdraw-invite status = %d, want 403", st)
	}
	if len(s.sessions.invitesFor("guest3")) != 1 {
		t.Fatal("intruder removed guest3's invite")
	}

	// Session owner can withdraw an invite issued by a member.
	if st, _ := callRoute(t, s, hostTok, "/sessions/withdraw-invite", map[string]any{"sessionId": sid, "inviteeId": "guest3"}); st != 200 {
		t.Fatalf("owner withdraw-invite status = %d, want 200", st)
	}
	if len(s.sessions.invitesFor("guest3")) != 0 {
		t.Fatal("owner withdraw did not remove invite")
	}

	// Inviter can also withdraw their own invite.
	callRoute(t, s, memberTok, "/sessions/send-invite", map[string]any{"sessionId": sid, "inviteeId": "guest3"})
	if st, _ := callRoute(t, s, memberTok, "/sessions/withdraw-invite", map[string]any{"sessionId": sid, "inviteeId": "guest3"}); st != 200 {
		t.Fatalf("inviter withdraw-invite status = %d, want 200", st)
	}
	if len(s.sessions.invitesFor("guest3")) != 0 {
		t.Fatal("inviter withdraw did not remove invite")
	}
}
