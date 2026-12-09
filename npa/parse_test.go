package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// Real output from a live node (WA2M-2 / MIKE), captured before any routes were
// locked. Two RF neighbours at the port's own QUALITY=1 with no lock marker and
// no nodes learned through them, and the tarpn-chat route locked by config.
const realRoutes = "MIKE:WA2M-2} Routes\r" +
	"> 2 N2IRZ-2   1 0\r" +
	"> 3 NF4L-2    1 0\r" +
	"> 32 WA2M-9    200 0!\r"

func TestParseRoutes(t *testing.T) {
	got := parseRoutes(realRoutes)

	want := []route{
		{Port: 2, Callsign: "N2IRZ-2", Quality: 1, Nodes: 0, Locked: false},
		{Port: 3, Callsign: "NF4L-2", Quality: 1, Nodes: 0, Locked: false},
		{Port: 32, Callsign: "WA2M-9", Quality: 200, Nodes: 0, Locked: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseRoutes:\n got %+v\nwant %+v", got, want)
	}
}

func TestParseRoutesLockMarkers(t *testing.T) {
	// DisplayRoute writes "!" for LOCKEDBYCONFIG, "!!" for LOCKEDBYSYSOP and
	// "!!!" for both. All three mean locked.
	in := "Routes\r" +
		"  1 AAA-1 200 3\r" +
		"> 2 BBB-2 200 3!\r" +
		"> 3 CCC-3 200 3!!\r" +
		"> 4 DDD-4 200 3!!!\r"

	got := parseRoutes(in)
	if len(got) != 4 {
		t.Fatalf("expected 4 routes, got %d (%+v)", len(got), got)
	}
	for i, wantLocked := range []bool{false, true, true, true} {
		if got[i].Locked != wantLocked {
			t.Errorf("route %s: locked = %v, want %v", got[i].Callsign, got[i].Locked, wantLocked)
		}
	}
}

func TestParseMHeard(t *testing.T) {
	// "%-10s %s %s\r" under a "Heard List for Port N" header.
	in := "MIKE:WA2M-2} Heard List for Port 2\r" +
		"N2IRZ-2    17-Aug-2026 08:21:31\r" +
		"N2IRZ-9    17-Aug-2026 08:19:02\r" +
		"K4XYZ-1*   17-Aug-2026 08:02:11 via N2IRZ-2*\r"

	got := parseMHeard(in)
	for _, want := range []string{"N2IRZ-2", "N2IRZ-9", "K4XYZ-1"} {
		if !got[want] {
			t.Errorf("expected %s in heard list, got %v", want, got)
		}
	}
	// The header must not be mistaken for a callsign.
	for _, bad := range []string{"MIKE:WA2M-2}", "HEARD", "LIST"} {
		if got[bad] {
			t.Errorf("header leaked into heard list as %q", bad)
		}
	}
}

func TestParseMHeardEmpty(t *testing.T) {
	got := parseMHeard("MIKE:WA2M-2} Heard List for Port 1\r")
	if len(got) != 0 {
		t.Fatalf("expected nothing heard, got %v", got)
	}
}

// The telnet server compares the username with strcmp (TelnetV6.c), so the
// login is case-sensitive, and the generated config writes the operator
// callsign in lower case in both LOGINPROMPT and USER. The callsign must
// therefore come back exactly as the node printed it. Upper-casing it here
// silently fails every login, and a failed login is invisible: the node just
// prompts again, so every later command is read as another username attempt.
func TestCallsignFromPromptPreservesCase(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"wa2m:", "wa2m"},
		{"\r\nwa2m:", "wa2m"},
		{"Welcome to MIKE\rwa2m:", "wa2m"},
		{"WA2M:", "WA2M"}, // an upper-case USER line is passed through too
		{"nothing", ""},   // no colon
		{"!!!!:", ""},     // not callsign-shaped
	} {
		if got := callsignFromPrompt(tc.in); got != tc.want {
			t.Errorf("callsignFromPrompt(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestReadNeighbours(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "node.conf")
	conf := `
# comment
NODE_CALL=WA2M-2
PORT_A_NEIGHBOR=N2IRZ-2
PORT_A_FRACK=12500
PORT_B_NEIGHBOR=NZ2Z-2
PORT_B_FRACK=9000
PORT_C_NEIGHBOR=NF4L-2
PORT_D_NEIGHBOR=
PORT_11_ENABLED=false
PORT_11_NEIGHBOR=W4ABC-2
PORT_12_ENABLED=true
PORT_12_NEIGHBOR=W4DEF-2
PORT_12_FRACK=15000
`
	if err := os.WriteFile(path, []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := readNeighbours(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]neighbour{
		"N2IRZ-2": {Port: 1, FrackMs: 12500},
		"NZ2Z-2":  {Port: 2, FrackMs: 9000},
		"NF4L-2":  {Port: 3, FrackMs: 9000},   // no FRACK line: generator default
		"W4DEF-2": {Port: 12, FrackMs: 15000}, // port 11 is disabled, so W4ABC-2 must not appear
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("readNeighbours:\n got %v\nwant %v", got, want)
	}
}

func TestPortsHearingSkipsTelnetPort(t *testing.T) {
	heard := map[int]map[string]bool{
		2:          {"N2IRZ-2": true},
		telnetPort: {"N2IRZ-2": true},
	}
	got := portsHearing(heard, "N2IRZ-2")
	if !reflect.DeepEqual(got, []int{2}) {
		t.Fatalf("portsHearing = %v, want [2]", got)
	}
}

// bb8's state when this was written: the TNCs for slots A and B enumerated the
// other way round, so N2IRZ-2 (slot A, FRACK 12500) is heard on port 2.
func bb8Neighbours() map[string]neighbour {
	return map[string]neighbour{
		"N2IRZ-2":  {Port: 1, FrackMs: 12500},
		"NZ2Z-2":   {Port: 2, FrackMs: 9000},
		"NF4L-2":   {Port: 3, FrackMs: 9000},
		"KO4QJF-2": {Port: 4, FrackMs: 9000},
	}
}

func TestBuildAssociationFollowsWhatIsHeard(t *testing.T) {
	located := map[string]int{"N2IRZ-2": 2, "NZ2Z-2": 1, "NF4L-2": 3, "KO4QJF-2": 4}
	got := buildAssociation(bb8Neighbours(), located, nil)
	want := []association{
		{Port: 1, Call: "NZ2Z-2", FrackMs: 9000, Source: "heard"},
		{Port: 2, Call: "N2IRZ-2", FrackMs: 12500, Source: "heard"},
		{Port: 3, Call: "NF4L-2", FrackMs: 9000, Source: "heard"},
		{Port: 4, Call: "KO4QJF-2", FrackMs: 9000, Source: "heard"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildAssociation:\n got %+v\nwant %+v", got, want)
	}
}

func TestBuildAssociationRemembersLockedRoutes(t *testing.T) {
	// After a restart the heard lists are empty, but the locks were saved.
	// A quiet neighbour keeps the port its route is locked to; an unlocked
	// route, a route on the telnet port and an unconfigured callsign do not
	// count, and a heard neighbour wins a port over a remembered one.
	existing := []route{
		{Port: 2, Callsign: "N2IRZ-2", Locked: true},
		{Port: 1, Callsign: "NZ2Z-2", Locked: false},
		{Port: 3, Callsign: "NF4L-2", Locked: true},
		{Port: 32, Callsign: "KO4QJF-2", Locked: true},
		{Port: 4, Callsign: "W9XYZ-2", Locked: true},
	}
	located := map[string]int{"KO4QJF-2": 3}
	got := buildAssociation(bb8Neighbours(), located, existing)
	want := []association{
		{Port: 2, Call: "N2IRZ-2", FrackMs: 12500, Source: "locked"},
		{Port: 3, Call: "KO4QJF-2", FrackMs: 9000, Source: "heard"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildAssociation:\n got %+v\nwant %+v", got, want)
	}
}

func TestMsPerTickFor(t *testing.T) {
	// 6.0.25.35 moved FRACK from 1/3 s ticks to 100 ms ticks.
	cases := map[string]int{
		"MIKE:WA2M-2} Version 6.0.25.38\r":          100, // bb8: FRACK=12500 reads back as 125
		"MIKE:WA2M-2} Version 6.0.25.35 (64 bit)\r": 100,
		"MIKE:WA2M-2} Version 6.0.25.34\r":          333,
		"MIKE:WA2M-2} Version 6.0.24.56\r":          333,
		"MIKE:WA2M-2} Version 6.0.21.40\r":          333,
		"MIKE:WA2M-2} Version 6.1.0.1\r":            100,
	}
	for in, want := range cases {
		got, err := msPerTickFor(in)
		if err != nil || got != want {
			t.Errorf("msPerTickFor(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	if _, err := msPerTickFor("MIKE:WA2M-2} Invalid command\r"); err == nil {
		t.Error("an unrecognised reply must not pick a unit")
	}
}

func TestFrackTicks(t *testing.T) {
	// Same rounding as cMain.c: PORTT1 = FRACK / tick.
	type c struct{ ms, tick, want int }
	for _, tc := range []c{
		{9000, 100, 90}, {12500, 100, 125}, {25500, 100, 255},
		{9000, 333, 27}, {12500, 333, 37}, {85000, 333, 255},
	} {
		got, err := frackTicks(tc.ms, tc.tick)
		if err != nil || got != tc.want {
			t.Errorf("frackTicks(%d, %d) = %d, %v; want %d", tc.ms, tc.tick, got, err, tc.want)
		}
	}
	for _, tc := range []c{{0, 100, 0}, {99, 100, 0}, {25600, 100, 0}, {85248, 333, 0}} {
		if _, err := frackTicks(tc.ms, tc.tick); err == nil {
			t.Errorf("frackTicks(%d, %d) should be out of range", tc.ms, tc.tick)
		}
	}
}

func TestParsePortValue(t *testing.T) {
	// PORTVAL writes the 12-character name trimmed at the first space, then
	// " %d" to read or " was %d now %d" to set.
	cases := map[string]int{
		"MIKE:WA2M-2} FRACK 27\r":             27,
		"FRACK 27\r":                          27,
		"MIKE:WA2M-2} FRACK was 90 now 125\r": 125,
	}
	for in, want := range cases {
		got, err := parsePortValue(in, "FRACK")
		if err != nil || got != want {
			t.Errorf("parsePortValue(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	if _, err := parsePortValue("MIKE:WA2M-2} Invalid Port\r", "FRACK"); err != errNoSuchPort {
		t.Errorf("Invalid Port: err = %v, want errNoSuchPort", err)
	}
	if _, err := parsePortValue("MIKE:WA2M-2} Password:\r", "FRACK"); err == nil {
		t.Error("a password challenge must not parse as a value")
	}
}

func TestWriteState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ports")
	assoc := []association{
		{Port: 1, Call: "NZ2Z-2", FrackMs: 9000, Source: "heard"},
		{Port: 2, Call: "N2IRZ-2", FrackMs: 12500, Source: "locked"},
	}
	now := time.Date(2026, 12, 9, 22, 0, 0, 0, time.UTC)
	if err := writeState(path, assoc, now); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "# tarpn-npa port/neighbour association, 2026-12-09T22:00:00Z\n" +
		"# port\tneighbour\tfrack_ms\tsource\n" +
		"1\tNZ2Z-2\t9000\theard\n" +
		"2\tN2IRZ-2\t12500\tlocked\n"
	if string(got) != want {
		t.Fatalf("state file:\n%s\nwant:\n%s", got, want)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Error("temporary file left behind")
	}
}
