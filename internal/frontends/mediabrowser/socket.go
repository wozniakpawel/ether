package mediabrowser

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/coder/websocket"
)

// displayMessageTimeoutMs is how long a DisplayMessage that is not a stop's
// reason stays up, in apps that honour TimeoutMs.
const displayMessageTimeoutMs = "10000"

func (i *instance) socket(w http.ResponseWriter, r *http.Request) {
	viewer, _, err := i.viewer(r)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	// The viewer is already authenticated from an explicit token (header or
	// query; this surface never reads cookies), so a page on another origin
	// cannot ride a viewer's session and the origin check guards nothing.
	// Packaged TV apps send "Origin: null", and web clients hosted elsewhere
	// send their own origin; Jellyfin accepts both.
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(i.life, cancel)
	defer stop()
	defer cancel()
	write := func(v map[string]any) error {
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			return err
		}
		id[6] = (id[6] & 0x0f) | 0x40
		id[8] = (id[8] & 0x3f) | 0x80
		v["MessageId"] = fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
		b, e := json.Marshal(v)
		if e != nil {
			return e
		}
		wc, done := context.WithTimeout(ctx, 5*time.Second)
		defer done()
		return conn.Write(wc, websocket.MessageText, b)
	}
	var events <-chan frontend.Event
	if i.host.Events != nil {
		dev := device(r)
		events, _ = i.host.Events.Subscribe(ctx, frontend.EventScope{Viewer: viewer, Protocol: i.protocol, Device: dev, EchoDeviceID: dev.ID})
	}
	var keepAlive any = 60
	if i.protocol == "emby" {
		keepAlive = "0,30"
	}
	if write(map[string]any{"MessageType": "ForceKeepAlive", "Data": keepAlive}) != nil {
		return
	}
	var sessionEvents <-chan frontend.Event
	var cancelSessions context.CancelFunc
	defer func() {
		if cancelSessions != nil {
			cancelSessions()
		}
	}()
	writeSessions := func() error {
		if i.host.Sessions == nil {
			return write(map[string]any{"MessageType": "Sessions", "Data": []any{}})
		}
		rows, err := i.sessionRows(ctx, viewer, device(r), clientAddress(r, i.host.ClientIP))
		if err != nil {
			return err
		}
		return write(map[string]any{"MessageType": "Sessions", "Data": rows})
	}
	var party <-chan frontend.PartyEvent
	if i.protocol == "jellyfin" && i.host.WatchParty != nil {
		ch, done := i.host.WatchParty.Subscribe(frontend.PartyActor{Viewer: viewer, Device: device(r), Protocol: i.protocol, Capabilities: frontend.PartyCapabilities{GroupEvents: true, SharedControls: true}})
		party = ch
		defer done()
	}
	incoming := make(chan string, 1)
	go func() {
		defer close(incoming)
		for {
			rc, done := context.WithTimeout(ctx, 60*time.Second)
			_, b, e := conn.Read(rc)
			done()
			if e != nil {
				return
			}
			var msg struct{ MessageType string }
			if json.Unmarshal(b, &msg) == nil {
				select {
				case incoming <- msg.MessageType:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-incoming:
			if !ok {
				return
			}
			switch msg {
			case "KeepAlive":
				if write(map[string]any{"MessageType": "KeepAlive"}) != nil {
					return
				}
			case "SessionsStart":
				if cancelSessions != nil {
					cancelSessions()
					cancelSessions = nil
					sessionEvents = nil
				}
				if i.host.Events != nil {
					sessionCtx, stopSessions := context.WithCancel(ctx)
					ch, err := i.host.Events.Subscribe(sessionCtx, frontend.EventScope{Viewer: viewer, Owner: viewer.IsOwner && !viewer.Delegated, Protocol: i.protocol})
					if err != nil {
						stopSessions()
					} else {
						sessionEvents, cancelSessions = ch, stopSessions
					}
				}
				if writeSessions() != nil {
					return
				}
			case "SessionsStop":
				if cancelSessions != nil {
					cancelSessions()
					cancelSessions = nil
				}
				sessionEvents = nil
			case "ScheduledTasksInfoStart":
				if write(map[string]any{"MessageType": "ScheduledTasksInfo", "Data": []any{}}) != nil {
					return
				}
			}
		case event, ok := <-sessionEvents:
			if !ok {
				sessionEvents = nil
				continue
			}
			if event.Type == "SessionStarted" || event.Type == "SessionUpdated" || event.Type == "SessionStopped" {
				if writeSessions() != nil {
					return
				}
			}
		case ev, ok := <-party:
			if !ok {
				party = nil
				continue
			}
			if msg, send := syncPlayFrame(ev); send && write(msg) != nil {
				return
			}
		case event, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			if event.Type == "SessionCommand" {
				dev := device(r)
				if event.Command == nil || dev.ID == "" || event.TargetProtocol != i.protocol || event.TargetDeviceID != dev.ID {
					continue
				}
				command := map[frontend.CommandKind]string{frontend.CommandStop: "Stop", frontend.CommandPause: "Pause", frontend.CommandUnpause: "Unpause", frontend.CommandSeek: "Seek"}[event.Command.Kind]
				if command != "" {
					data := map[string]any{"Command": command}
					if event.Command.Kind == frontend.CommandSeek {
						data["SeekPositionTicks"] = event.Command.Position.Nanoseconds() / 100
					}
					if event.ActorViewerID > 0 {
						if actor, err := ids.GUID(ids.User, event.ActorViewerID); err == nil {
							data["ControllingUserId"] = actor
						}
					}
					if write(map[string]any{"MessageType": "Playstate", "Data": data}) != nil {
						return
					}
					continue
				}
				if event.ActorViewerID <= 0 {
					continue
				}
				actor, err := ids.GUID(ids.User, event.ActorViewerID)
				if err != nil {
					continue
				}
				name := ""
				arguments := map[string]string{}
				switch event.Command.Kind {
				case frontend.CommandSetAudio:
					name = "SetAudioStreamIndex"
					arguments["Index"] = strconv.Itoa(event.Command.StreamIndex)
				case frontend.CommandSetSubtitle:
					name = "SetSubtitleStreamIndex"
					arguments["Index"] = strconv.Itoa(event.Command.StreamIndex)
				case frontend.CommandMessage:
					name = "DisplayMessage"
					arguments["Header"] = "Ether"
					arguments["Text"] = event.Command.Message
					if !event.Command.Sticky {
						// With a timeout Jellyfin Web shows a toast; without
						// one, a dialog over the picture that waits for a tap.
						arguments["TimeoutMs"] = displayMessageTimeoutMs
					}
				}
				if name != "" && write(map[string]any{"MessageType": "GeneralCommand", "Data": map[string]any{"Name": name, "ControllingUserId": actor, "Arguments": arguments}}) != nil {
					return
				}
				continue
			}
			if event.Type == "LibraryChanged" && event.Item != 0 {
				id := ids.RatingKeyGUID(event.Item)
				data := map[string]any{"ItemsAdded": []string{id}, "ItemsUpdated": []string{}, "ItemsRemoved": []string{}, "FoldersAddedTo": []string{}, "FoldersRemovedFrom": []string{}, "CollectionFolders": []string{}}
				if event.Cause == frontend.EventCauseItemUpdated {
					data["ItemsAdded"] = []string{}
					data["ItemsUpdated"] = []string{id}
				}
				if len(event.RowIDs) > 0 {
					folders := make([]string, 0, len(event.RowIDs))
					for _, rowID := range event.RowIDs {
						folders = append(folders, i.personalRowFolders(r, event.ViewerID, rowID)...)
					}
					data["ItemsAdded"] = []string{}
					data["ItemsUpdated"] = []string{id}
					data["CollectionFolders"] = folders
					i.InvalidatePersonalHome(event.ViewerID)
				}
				if write(map[string]any{"MessageType": "LibraryChanged", "Data": data}) != nil {
					return
				}
				continue
			}
			if event.Type != "UserDataChanged" || i.host.Experience == nil {
				continue
			}
			id, st, ok := i.eventUserData(ctx, viewer, device(r), event)
			if !ok {
				continue
			}
			userID, _ := ids.GUID(ids.User, viewer.ID)
			dataDTO := i.userDataDTO(id, st)
			dataDTO["Key"] = id
			dataDTO["ItemId"] = id
			payload := map[string]any{"UserId": userID, "UserDataList": []any{dataDTO}}
			if write(map[string]any{"MessageType": "UserDataChanged", "Data": payload}) != nil {
				return
			}
		}
	}
}
