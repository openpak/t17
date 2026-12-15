package main

import (
	"log"
	"net/http"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"

	"openpak/t17/redact"
)

// Sessions and invites, held in memory, plus the pushes that tell the other player about them.
//
// A session only exists for the client once the server remembers it: an invite has to be recorded
// against the invitee, pushed to them so their UI notices, returned by their /sessions/list-invites,
// and resolved by /sessions/accept-invite to the SAME session with both players in it. Deriving a
// session per connection, which is what this did before, cannot carry an invite between two consoles.
//
// Sessions die with the server, which is right for a lobby: nobody is in one across a restart. Pending
// invites are player state and live in Postgres (durable.go).
type sessionStore struct {
	mu      sync.Mutex
	byID    map[string]*session
	invites map[string][]invite // keyed by invitee; only before the database is attached
	pool    *pgxpool.Pool       // pending invites live in Postgres (t17_invites, durable.go)
}

type session struct {
	ID         string
	Owner      string
	Type       string
	MaxPlayers int
	CanInvite  bool
	Closed     bool
	Chunk      any
	Platforms  any
	Players    []string // global player ids, owner first
}

type invite struct {
	SessionID string
	Inviter   string
	Invitee   string
	Type      string
	Platforms any
}

func (st *sessionStore) put(s *session) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.byID == nil {
		st.byID = map[string]*session{}
	}
	st.byID[s.ID] = s
}

func (st *sessionStore) get(id string) *session {
	st.mu.Lock()
	defer st.mu.Unlock()

	return st.byID[id]
}

func (st *sessionStore) ownerOf(id string) string {
	st.mu.Lock()
	defer st.mu.Unlock()
	if s := st.byID[id]; s != nil {
		return s.Owner
	}

	return ""
}

func (st *sessionStore) playersIfMember(id, player string) ([]string, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.byID[id]
	if s == nil {
		return nil, false
	}
	for _, p := range s.Players {
		if p == player {
			return append([]string(nil), s.Players...), true
		}
	}

	return nil, false
}

func (st *sessionStore) updateOwned(id, actor string, fn func(*session)) (*session, int) {
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.byID[id]
	if s == nil {
		return nil, http.StatusNotFound
	}
	if s.Owner != actor {
		return nil, http.StatusForbidden
	}
	fn(s)
	cp := *s
	cp.Players = append([]string(nil), s.Players...)

	return &cp, http.StatusOK
}

func (st *sessionStore) closeOwned(id, actor string) ([]string, int) {
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.byID[id]
	if s == nil {
		return nil, http.StatusNotFound
	}
	if s.Owner != actor {
		return nil, http.StatusForbidden
	}
	players := append([]string(nil), s.Players...)
	delete(st.byID, id)

	return players, http.StatusOK
}

// join adds a player and reports the members who were already there, so they can be told.
func (st *sessionStore) join(id, player string) (*session, []string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.byID[id]
	if s == nil {
		return nil, nil
	}
	existing := append([]string(nil), s.Players...)
	for _, p := range s.Players {
		if p == player {
			return s, existing
		}
	}
	s.Players = append(s.Players, player)

	return s, existing
}

// leave removes a player and reports who remains.
func (st *sessionStore) leave(id, player string) (*session, []string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.byID[id]
	if s == nil {
		return nil, nil
	}
	kept := s.Players[:0]
	for _, p := range s.Players {
		if p != player {
			kept = append(kept, p)
		}
	}
	s.Players = kept
	if len(s.Players) == 0 {
		delete(st.byID, id)
	}

	return s, append([]string(nil), s.Players...)
}

func (st *sessionStore) addInvite(in invite) {
	if pool := st.dbPool(); pool != nil {
		st.dbAddInvite(pool, in)
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.invites == nil {
		st.invites = map[string][]invite{}
	}
	for _, existing := range st.invites[in.Invitee] {
		if existing.SessionID == in.SessionID {
			return // already invited to this one
		}
	}
	st.invites[in.Invitee] = append(st.invites[in.Invitee], in)
}

func (st *sessionStore) takeInvite(invitee, sessionID string) (invite, bool) {
	if pool := st.dbPool(); pool != nil {
		return st.dbTakeInvite(pool, invitee, sessionID)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	list := st.invites[invitee]
	for i, in := range list {
		if in.SessionID == sessionID || sessionID == "" {
			st.invites[invitee] = append(list[:i:i], list[i+1:]...)

			return in, true
		}
	}

	return invite{}, false
}

func (st *sessionStore) takeInviteAuthorized(invitee, sessionID, actor string) (invite, int) {
	if pool := st.dbPool(); pool != nil {
		return st.dbTakeInviteAuthorized(pool, invitee, sessionID, actor)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	list := st.invites[invitee]
	for i, in := range list {
		if in.SessionID == sessionID || sessionID == "" {
			s := st.byID[in.SessionID]
			if in.Inviter != actor && (s == nil || s.Owner != actor) {
				return invite{}, http.StatusForbidden
			}
			st.invites[invitee] = append(list[:i:i], list[i+1:]...)

			return in, http.StatusOK
		}
	}

	return invite{}, http.StatusNotFound
}

func (st *sessionStore) invitesFor(invitee string) []invite {
	if pool := st.dbPool(); pool != nil {
		return st.dbInvitesFor(pool, invitee)
	}
	st.mu.Lock()
	defer st.mu.Unlock()

	return append([]invite(nil), st.invites[invitee]...)
}

// The session-system message types, from the dispatcher's jump table at 0x6821a0: it subtracts 2000
// and allows twelve cases, the same numbers the request builders use.
const (
	msgSessionUpdated  = 2000
	msgSessionClosed   = 2001
	msgPlayerLeft      = 2004
	msgPlayerJoined    = 2005
	msgInviteReceived  = 2007
	msgInviteSent      = 2008
	msgInviteWithdrawn = 2009
	msgInviteAccepted  = 2010
	msgInviteRejected  = 2011
	// The session system's name on the wire. The client's message arm (0x694180) asks 0x691210
	// whether a push is for one of its own systems, and that compares messageSystemId with four
	// names: "FRND", "SESN", "CORE", "SRVC". Anything else is handed to the game as an application
	// message. This was "2" -- the session system's number in the request factory, which is not
	// what the wire carries -- so no session push was ever seen by the session system: the invite
	// a host sent in answer to a join request arrived, and the joiner timed out waiting for it.
	sessionSystemID        = "SESN"
	messageProtocolVersion = "1"
)

// push sends one server message to a player, if they are connected. The envelope is what
// __ParseJSONObject and its message arm (0x694180) read: `action` at the frame root, then `body`
// holding messageSystemId (a string), messageType (a number), from, messageProtocolVersion, and the
// payload under `message`. A body without an inner `message` is refused with
// "No inner Message Body for Message".
func (s *server) push(to, from string, messageType int, payload map[string]any) {
	c := s.conn(to)
	if c == nil {
		return // not online; their list-invites will carry it when they next ask
	}
	frame := map[string]any{
		"action": "message",
		"body": map[string]any{
			"messageSystemId":        sessionSystemID,
			"messageType":            messageType,
			"messageProtocolVersion": messageProtocolVersion,
			"from":                   from,
			"message":                payload,
		},
	}
	if err := c.sendJSON(frame); err != nil {
		log.Printf("[t17] push %d to %s failed: %v", messageType, redact.Tag(to), redact.Err(err))

		return
	}
	log.Printf("[t17] push %d to %s from %s", messageType, redact.Tag(to), redact.Tag(from))
}

// pushAll sends to everyone in the list except `except`.
func (s *server) pushAll(players []string, except, from string, messageType int, payload map[string]any) {
	for _, p := range players {
		if p != except {
			s.push(p, from, messageType, payload)
		}
	}
}

// relay is /messaging/send: a message from the game itself, addressed to other players, that the
// server carries without reading. Moving Out 2 joins a session with one -- system "XPSM", type 1,
// {"m_t17SenderId", "m_sessionId"}, sent to the host -- and waits for the host's answer; with no
// route here the host never heard, and the joiner gave up after its timeout with "unable to join
// online session".
//
// The request names its target as `to`: a globalPlayerId, a list of globalPlayerIds, or a sessionId
// (everyone in it), less anyone in `exclude`. What goes out keeps the sender's own messageSystemId,
// messageType and messageProtocolVersion, and `message` exactly as it came: the client's parser
// (0x694180) hands a message for a system it does not own to the game as a STRING.
func (c *client) relay(in map[string]any) (int, map[string]any) {
	from := c.playerID()
	if sysID, _ := in["messageSystemId"].(string); strings.EqualFold(strings.TrimSpace(sysID), sessionSystemID) {
		log.Printf("[t17] relay: %s rejected spoofed %s frame", redact.Tag(from), sessionSystemID)

		return http.StatusForbidden, map[string]any{}
	}
	to, _ := in["to"].(map[string]any)

	var targets []string
	if id, _ := to["globalPlayerId"].(string); id != "" {
		targets = append(targets, id)
	}
	if ids, _ := to["globalPlayerIds"].([]any); len(ids) > 0 {
		for _, id := range ids {
			if s, _ := id.(string); s != "" {
				targets = append(targets, s)
			}
		}
	}
	if id, _ := to["sessionId"].(string); id != "" {
		players, ok := c.s.sessions.playersIfMember(id, from)
		if !ok {
			log.Printf("[t17] relay: %s is not a member of session %s", redact.Tag(from), redact.Tag(id))

			return http.StatusForbidden, map[string]any{}
		}
		targets = append(targets, players...)
	}
	skip := map[string]bool{from: true}
	if ids, _ := to["exclude"].([]any); len(ids) > 0 {
		for _, id := range ids {
			if s, _ := id.(string); s != "" {
				skip[s] = true
			}
		}
	}

	body := map[string]any{"from": from}
	for _, k := range []string{"messageSystemId", "messageType", "messageProtocolVersion", "message"} {
		if v, ok := in[k]; ok {
			body[k] = v
		}
	}
	for _, target := range targets {
		if skip[target] {
			continue
		}
		skip[target] = true
		peer := c.s.conn(target)
		if peer == nil {
			log.Printf("[t17] relay %v/%v from %s: %s is not online", in["messageSystemId"], in["messageType"], redact.Tag(from), redact.Tag(target))

			continue
		}
		if err := peer.sendJSON(map[string]any{"action": "message", "body": body}); err != nil {
			log.Printf("[t17] relay to %s failed: %v", redact.Tag(target), redact.Err(err))

			continue
		}
		log.Printf("[t17] relay %v/%v to %s from %s", in["messageSystemId"], in["messageType"], redact.Tag(target), redact.Tag(from))
	}

	return http.StatusOK, map[string]any{}
}
