package main

// MPRIS over D-Bus, so media keys (playerctl), waybar and other desktop widgets can control muse-tui.
// D-Bus calls arrive on godbus goroutines; they are forwarded to the Bubble Tea loop as mprisMsg so all
// player state is only ever touched from Update. State flows back out through syncMPRIS on each tick.

import (
	"fmt"
	"net/url"
	"os"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"
	"github.com/godbus/dbus/v5/prop"
)

const (
	mprisPath   = "/org/mpris/MediaPlayer2"
	mprisRoot   = "org.mpris.MediaPlayer2"
	mprisPlayer = "org.mpris.MediaPlayer2.Player"
)

type mprisMsg string

type MPRIS struct {
	conn  *dbus.Conn
	props *prop.Properties
	send  func(tea.Msg)

	status  string
	trackID int64
}

type mprisRootObj struct{ m *MPRIS }

func (r mprisRootObj) Raise() *dbus.Error { return nil }
func (r mprisRootObj) Quit() *dbus.Error  { r.m.send(mprisMsg("Quit")); return nil }

type mprisPlayerObj struct{ m *MPRIS }

func (p mprisPlayerObj) cmd(s string) *dbus.Error { p.m.send(mprisMsg(s)); return nil }
func (p mprisPlayerObj) Next() *dbus.Error        { return p.cmd("Next") }
func (p mprisPlayerObj) Previous() *dbus.Error    { return p.cmd("Previous") }
func (p mprisPlayerObj) Pause() *dbus.Error       { return p.cmd("Pause") }
func (p mprisPlayerObj) PlayPause() *dbus.Error   { return p.cmd("PlayPause") }
func (p mprisPlayerObj) Stop() *dbus.Error        { return p.cmd("Stop") }
func (p mprisPlayerObj) Play() *dbus.Error        { return p.cmd("Play") }
func (p mprisPlayerObj) SeekBy(us int64) *dbus.Error {
	p.m.send(mprisSeekMsg(float64(us) / 1e6))
	return nil
}
func (p mprisPlayerObj) SetPosition(_ dbus.ObjectPath, us int64) *dbus.Error {
	p.m.send(mprisSetPosMsg(float64(us) / 1e6))
	return nil
}
func (p mprisPlayerObj) OpenUri(string) *dbus.Error { return nil }

type mprisSeekMsg float64
type mprisSetPosMsg float64

// StartMPRIS registers muse-tui on the session bus. It returns nil (and muse-tui runs without media-key
// support) if there is no session bus.
func StartMPRIS(send func(tea.Msg)) *MPRIS {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return nil
	}
	m := &MPRIS{conn: conn, send: send, status: "Stopped", trackID: -1}

	ro := func(v any) *prop.Prop { return &prop.Prop{Value: v, Emit: prop.EmitTrue} }
	props, err := prop.Export(conn, mprisPath, prop.Map{
		mprisRoot: {
			"CanQuit":             ro(true),
			"CanRaise":            ro(false),
			"HasTrackList":        ro(false),
			"Identity":            ro("Muse"),
			"DesktopEntry":        ro("muse-tui"),
			"SupportedUriSchemes": ro([]string{}),
			"SupportedMimeTypes":  ro([]string{}),
		},
		mprisPlayer: {
			"PlaybackStatus": ro("Stopped"),
			"LoopStatus":     ro("None"),
			"Rate":           ro(1.0),
			"Shuffle":        ro(false),
			"Metadata":       ro(map[string]dbus.Variant{}),
			"Volume":         ro(1.0),
			"Position":       {Value: int64(0), Emit: prop.EmitFalse},
			"MinimumRate":    ro(1.0),
			"MaximumRate":    ro(1.0),
			"CanGoNext":      ro(true),
			"CanGoPrevious":  ro(true),
			"CanPlay":        ro(true),
			"CanPause":       ro(true),
			"CanSeek":        ro(true),
			"CanControl":     ro(true),
		},
	})
	if err != nil {
		conn.Close()
		return nil
	}
	m.props = props

	_ = conn.Export(mprisRootObj{m}, mprisPath, mprisRoot)
	_ = conn.ExportWithMap(mprisPlayerObj{m}, map[string]string{"SeekBy": "Seek"}, mprisPath, mprisPlayer)
	playerMethods := introspect.Methods(mprisPlayerObj{m})
	for i := range playerMethods {
		if playerMethods[i].Name == "SeekBy" {
			playerMethods[i].Name = "Seek"
		}
	}
	node := &introspect.Node{
		Name: mprisPath,
		Interfaces: []introspect.Interface{
			introspect.IntrospectData,
			prop.IntrospectData,
			{Name: mprisRoot, Methods: introspect.Methods(mprisRootObj{m}), Properties: props.Introspection(mprisRoot)},
			{Name: mprisPlayer, Methods: playerMethods, Properties: props.Introspection(mprisPlayer)},
		},
	}
	_ = conn.Export(introspect.NewIntrospectable(node), mprisPath, "org.freedesktop.DBus.Introspectable")

	name := "org.mpris.MediaPlayer2.muse"
	reply, err := conn.RequestName(name, dbus.NameFlagDoNotQueue)
	if err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		// Another muse-tui already owns the plain name; take a per-process one.
		name = fmt.Sprintf("%s.instance%d", name, os.Getpid())
		if _, err := conn.RequestName(name, dbus.NameFlagDoNotQueue); err != nil {
			conn.Close()
			return nil
		}
	}
	return m
}

func (m *MPRIS) Close() {
	if m != nil {
		m.conn.Close()
	}
}

// Sync publishes the model's current state; cheap to call every tick since it only emits on change.
func (m *MPRIS) Sync(md *model) {
	if m == nil {
		return
	}
	status := "Stopped"
	switch {
	case md.stopped || md.playing == nil:
	case md.eng.Paused():
		status = "Paused"
	default:
		status = "Playing"
	}
	pos := int64(0)
	if status != "Stopped" {
		pos = int64(md.eng.Position() * 1e6)
	}
	m.props.SetMust(mprisPlayer, "Position", pos)

	var id int64 = -1
	if md.playing != nil && status != "Stopped" {
		id = md.playing.ID
	}
	if id != m.trackID {
		m.trackID = id
		meta := map[string]dbus.Variant{}
		if t := md.playing; id >= 0 {
			meta["mpris:trackid"] = dbus.MakeVariant(dbus.ObjectPath(fmt.Sprintf("/org/muse/track/%d", t.ID)))
			meta["xesam:title"] = dbus.MakeVariant(t.titleOrFile())
			meta["xesam:url"] = dbus.MakeVariant((&url.URL{Scheme: "file", Path: t.Path}).String())
			if t.Duration > 0 {
				meta["mpris:length"] = dbus.MakeVariant(int64(t.Duration * 1e6))
			}
			if t.Artist != "" {
				meta["xesam:artist"] = dbus.MakeVariant([]string{t.Artist})
			}
			if t.Album != "" {
				meta["xesam:album"] = dbus.MakeVariant(t.Album)
			}
			if t.Genre != "" {
				meta["xesam:genre"] = dbus.MakeVariant([]string{t.Genre})
			}
		}
		m.props.SetMust(mprisPlayer, "Metadata", meta)
	}
	if status != m.status {
		m.status = status
		m.props.SetMust(mprisPlayer, "PlaybackStatus", status)
	}
	setIf := func(name string, v any) {
		if cur, err := m.props.Get(mprisPlayer, name); err != nil || cur.Value() != v {
			m.props.SetMust(mprisPlayer, name, v)
		}
	}
	setIf("Shuffle", md.shuffle)
	setIf("LoopStatus", []string{"None", "Playlist", "Track"}[md.repeat])
	setIf("Volume", md.eng.Volume())
}
