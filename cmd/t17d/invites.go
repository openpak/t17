package main

import (
	"log"
	"net/http"

	"openpak/t17/redact"
)

// The invite and membership operations, each of which has to tell the other players about itself.
// The message numbers are the session system's, from the dispatcher's jump table at 0x6821a0.
//
// Wherever that dispatcher reads a person it reads a whole PLAYER, with the same parser a session's
// `players` go through (0x696370) -- never a bare id. It was handed ids: the Switch received its
// invite (2007), failed "Cannot parst Inviter JSON", dropped it, and never accepted; the player
// could only wait and be told "unable to join online session". Read from the dispatcher:
//
//	2005 PlayerJoined     the player's fields at the payload ROOT, beside sessionId
//	2007 InviteReceived   inviter is a player
//	2008 InviteSent       invitee is a player
//	2009 InviteWithdrawn  inviter is a player, invitee an id
//	2010 InviteAccepted   invitee is a player
//	2011 InviteRejected   invitee is a player
//
// and /sessions/list-invites (0x686650) reads `inviter` the same way.

func (c *client) listInvites() []any {
	stored := c.s.sessions.invitesFor(c.playerID())
	out := make([]any, 0, len(stored))
	for _, in := range stored {
		out = append(out, map[string]any{
			"sessionId":          in.SessionID,
			"inviter":            c.playerOf(in.Inviter),
			"invitee":            in.Invitee,
			"type":               in.Type,
			"supportedPlatforms": in.Platforms,
		})
	}

	return out
}

func (c *client) sendInvite(in map[string]any) map[string]any {
	sessionID, _ := in["sessionId"].(string)
	invitee, _ := in["inviteeId"].(string)
	if invitee == "" {
		invitee, _ = in["invitee"].(string)
	}
	inviter := c.playerID()
	s := c.s.sessions.get(sessionID)
	if s == nil || invitee == "" {
		log.Printf("[t17] send-invite: no session %s or no invitee (%s)", redact.Tag(sessionID), redact.Tag(invitee))

		return map[string]any{}
	}

	rec := invite{SessionID: s.ID, Inviter: inviter, Invitee: invitee, Type: s.Type, Platforms: s.Platforms}
	c.s.sessions.addInvite(rec)

	payload := func(inviterIs, inviteeIs any) map[string]any {
		return map[string]any{
			"sessionId":          s.ID,
			"inviter":            inviterIs,
			"invitee":            inviteeIs,
			"type":               s.Type,
			"supportedPlatforms": s.Platforms,
		}
	}
	c.s.push(invitee, inviter, msgInviteReceived, payload(c.playerOf(inviter), invitee))
	c.s.push(inviter, inviter, msgInviteSent, payload(inviter, c.playerOf(invitee)))

	return map[string]any{"sessionId": s.ID, "invitee": invitee, "type": s.Type}
}

func (c *client) acceptInvite(in map[string]any) (int, map[string]any) {
	sessionID, _ := in["sessionId"].(string)
	me := c.playerID()
	rec, had := c.s.sessions.takeInvite(me, sessionID)
	if !had {
		log.Printf("[t17] accept-invite: %s has no invite for %s", redact.Tag(me), redact.Tag(sessionID))

		return http.StatusForbidden, map[string]any{}
	}
	if sessionID == "" {
		sessionID = rec.SessionID
	}
	s, existing := c.s.sessions.join(sessionID, me)
	if s == nil {
		log.Printf("[t17] accept-invite: %s has no session %s", redact.Tag(me), redact.Tag(sessionID))

		return http.StatusNotFound, map[string]any{}
	}

	joined := c.playerOf(me)
	joined["sessionId"] = s.ID
	c.s.pushAll(existing, me, me, msgPlayerJoined, joined)
	if rec.Inviter != "" {
		c.s.push(rec.Inviter, me, msgInviteAccepted, map[string]any{
			"sessionId": s.ID, "invitee": c.playerOf(me), "type": s.Type,
		})
	}

	return http.StatusOK, map[string]any{"session": c.wire(s)}
}

func (c *client) updateSession(in map[string]any) (int, map[string]any) {
	sessionID, _ := in["sessionId"].(string)
	me := c.playerID()
	s, status := c.s.sessions.updateOwned(sessionID, me, func(s *session) {
		if chunk, ok := in["chunk"]; ok {
			s.Chunk = chunk
		}
		if n, ok := in["maxPlayers"].(float64); ok && n >= 1 {
			s.MaxPlayers = int(n)
		}
		if v, ok := in["membersCanInviteOthers"].(bool); ok {
			s.CanInvite = v
		}
		if v, ok := in["closedToNewPlayers"].(bool); ok {
			s.Closed = v
		}
		if v, ok := in["supportedPlatforms"]; ok {
			s.Platforms = v
		}
	})
	if status != http.StatusOK {
		if status == http.StatusForbidden {
			log.Printf("[t17] update-session: %s is not owner of %s", redact.Tag(me), redact.Tag(sessionID))
		}
		return status, map[string]any{}
	}

	c.s.pushAll(s.Players, me, me, msgSessionUpdated, map[string]any{
		"sessionId":              s.ID,
		"chunk":                  s.Chunk,
		"maxPlayers":             s.MaxPlayers,
		"membersCanInviteOthers": s.CanInvite,
		"closedToNewPlayers":     s.Closed,
		"supportedPlatforms":     s.Platforms,
	})

	return http.StatusOK, map[string]any{"session": c.wire(s)}
}

func (c *client) leaveSession(in map[string]any) map[string]any {
	sessionID, _ := in["sessionId"].(string)
	me := c.playerID()
	s, remaining := c.s.sessions.leave(sessionID, me)
	if s == nil {
		return map[string]any{}
	}
	c.s.pushAll(remaining, me, me, msgPlayerLeft, map[string]any{
		"sessionId":      s.ID,
		"globalPlayerId": me,
		"reason":         "left",
	})

	return map[string]any{}
}

func (c *client) closeSession(in map[string]any) (int, map[string]any) {
	sessionID, _ := in["sessionId"].(string)
	me := c.playerID()
	players, status := c.s.sessions.closeOwned(sessionID, me)
	if status != http.StatusOK {
		if status == http.StatusForbidden {
			log.Printf("[t17] close-session: %s is not owner of %s", redact.Tag(me), redact.Tag(sessionID))
		}
		return status, map[string]any{}
	}
	c.s.pushAll(players, me, me, msgSessionClosed, map[string]any{"sessionId": sessionID})

	return http.StatusOK, map[string]any{}
}

func (c *client) rejectInvite(in map[string]any) map[string]any {
	sessionID, _ := in["sessionId"].(string)
	me := c.playerID()
	rec, _ := c.s.sessions.takeInvite(me, sessionID)
	if rec.Inviter != "" {
		c.s.push(rec.Inviter, me, msgInviteRejected, map[string]any{
			"sessionId": rec.SessionID, "invitee": c.playerOf(me), "type": rec.Type,
		})
	}

	return map[string]any{}
}

func (c *client) withdrawInvite(in map[string]any) (int, map[string]any) {
	sessionID, _ := in["sessionId"].(string)
	invitee, _ := in["inviteeId"].(string)
	if invitee == "" {
		invitee, _ = in["invitee"].(string)
	}
	me := c.playerID()
	rec, status := c.s.sessions.takeInviteAuthorized(invitee, sessionID, me)
	if status != http.StatusOK {
		if status == http.StatusForbidden {
			log.Printf("[t17] withdraw-invite: %s not allowed to withdraw invite for %s on %s", redact.Tag(me), redact.Tag(invitee), redact.Tag(sessionID))
		}
		return status, map[string]any{}
	}
	c.s.push(invitee, me, msgInviteWithdrawn, map[string]any{
		"sessionId": rec.SessionID, "inviter": c.playerOf(me), "invitee": invitee,
	})

	return http.StatusOK, map[string]any{}
}
