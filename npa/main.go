// tarpn-npa - neighbour/port association.
//
// Locks the NetROM route for each configured neighbour to the port it is
// actually heard on.
//
// Why this has to exist: every RF port is generated with
// IGNOREUNLOCKEDROUTES=1, and LinBPQ discards a NODES broadcast whose route is
// not locked (L3Code.c):
//
//	if ((ROUTE->NEIGHBOUR_FLAG) == 0)	// not a LOCKED ROUTE
//	    if (PORT->IgnoreUnlocked)
//	        return;
//
// Nothing in the generated config locks the NinoTNC ports, because /dev/ttyACM*
// numbering follows kernel enumeration order - the neighbour named in slot A is
// not reliably on port 1. So the association has to be discovered from what is
// actually being heard, which is what this does: MH per port, match against the
// neighbours named in node.conf, then lock.
//
// This replaces the closed-source 32-bit neighbor_port_association.app. That
// binary shipped unstripped, and its symbols gave the mechanism directly:
// RTS_GetTelnetConnectionToNode, LogIntoTelnetAndGetNeighborsHeardLists,
// CmpCallsignWithNodeInitNeighbor_SetAssigned,
// FillInNodePortCallsignAndRouteLockString, LogIntoTelnetAndSetRouteAndFrack -
// building "r <call> <port> 200 !" from the literals "r " and " 200 !".
//
// What it does on each run:
//
//   - Locks each neighbour's route to the port it is heard on ("ROUTES <call>
//     <port> 200 !"), as the legacy app did.
//   - Sets each neighbour's FRACK on the port it was found on ("FRACK <port>
//     <ticks>"), as the legacy app's LogIntoTelnetAndSetRouteAndFrack did. The
//     generated config renders PORT_x_FRACK into port x, which is only right
//     while the TNCs enumerate in slot order; this makes the value follow the
//     neighbour instead of the USB slot.
//   - Writes the association it found to a state file, so TINFO can show which
//     neighbour is really on each port rather than which slot names it.
//
// One thing the legacy app did is deliberately not done: "C <port> !" to
// connect to the neighbour. Links come up on demand; keying a transmitter
// purely to populate a table is airtime for nothing.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var Version = "dev"

const (
	defaultNode    = "127.0.0.1:8010"
	defaultConfig  = "/etc/tarpn/node.conf"
	defaultQuality = 200
	defaultState   = "/var/lib/tarpn/npa/ports"
	defaultFrackMs = 9000

	// LinBPQ keeps a port's FRACK as a tick count in a single byte, and the
	// FRACK command reads and writes that byte directly. The tick changed in
	// 6.0.25.35 (cMain.c went from PORTT1 = FRACK / 333 to FRACK / 100, "Now
	// 100 mS"), so the unit has to come from the node's version.
	maxFrackTick = 255

	// The telnet port. Routes on it belong to NetROM-over-TCP attachments such
	// as tarpn-chat, which are locked by config and have no RF port to discover.
	telnetPort = 32

	// Ports 1-10 are the NinoTNC slots A-J, 11 and 12 the manual serial ports.
	// Nothing above that carries a neighbour in this configuration.
	maxRFPort = 12
)

// errNoSuchPort means the node has no such port, which is the normal answer for
// most of the scan range on a node with a few radios.
var errNoSuchPort = errors.New("no such port")

// neighbour is one neighbour named in node.conf.
type neighbour struct {
	// Port is the port the slot it is named in generates, which is only where
	// it really is if the TNCs enumerated in slot order.
	Port int
	// FrackMs is the FRACK node.conf gives it, in milliseconds.
	FrackMs int
}

// association is a neighbour this run has placed on a port.
type association struct {
	Port    int
	Call    string
	FrackMs int
	// Source is "heard" when the neighbour is in this run's heard list for
	// the port, or "locked" when it was not heard this time but its route is
	// still locked there from an earlier run.
	Source string
}

type route struct {
	Port     int
	Callsign string
	Quality  int
	Nodes    int
	Locked   bool
}

// conn wraps the telnet session to the node.
type conn struct {
	c        net.Conn
	r        *bufio.Reader
	callsign string
	verbose  bool
}

func main() {
	var (
		nodeAddr = flag.String("node", defaultNode, "LinBPQ telnet address")
		confPath = flag.String("config", defaultConfig, "node.conf to read neighbours from")
		state    = flag.String("state", defaultState, "file to write the port/neighbour association to (empty: don't)")
		quality  = flag.Int("quality", defaultQuality, "route quality to set when locking")
		dryRun   = flag.Bool("dry-run", false, "report what would change, send nothing")
		verbose  = flag.Bool("verbose", false, "log every command and reply")
		showVer  = flag.Bool("version", false, "print version and exit")
	)
	flag.Usage = usage
	flag.Parse()

	if *showVer {
		fmt.Printf("tarpn-npa %s\n", Version)
		return
	}

	if err := run(*nodeAddr, *confPath, *state, *quality, *dryRun, *verbose); err != nil {
		fmt.Fprintf(os.Stderr, "tarpn-npa: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `tarpn-npa - lock each neighbour's route to the port it is heard on

Reads the neighbours named in node.conf, asks the node which callsigns it has
heard on each port, and locks the route where the two agree. Without a locked
route LinBPQ ignores a neighbour's node broadcasts, because RF ports are
generated with IGNOREUNLOCKEDROUTES=1.

It then sets each neighbour's FRACK from node.conf on the port it was found
on, and records which neighbour is on which port in the state file.

Usage: tarpn-npa [options]

`)
	flag.PrintDefaults()
}

func run(nodeAddr, confPath, statePath string, quality int, dryRun, verbose bool) error {
	wanted, err := readNeighbours(confPath)
	if err != nil {
		return err
	}
	if len(wanted) == 0 {
		fmt.Println("no neighbours configured in " + confPath + "; nothing to do")
		return nil
	}

	nc, err := dial(nodeAddr, verbose)
	if err != nil {
		return err
	}
	defer nc.close()

	existing, err := nc.routes()
	if err != nil {
		return fmt.Errorf("reading the route table: %w", err)
	}

	// Scan every RF port the config can describe, not just the ones with a
	// neighbour configured. The reason this program exists is that the slot a
	// neighbour is configured in need not be the port it is on, and that
	// includes moving onto a port nothing was configured for. Ports the node
	// does not have answer "Invalid Port" and are skipped quietly.
	heard := map[int]map[string]bool{}
	for port := 1; port <= maxRFPort; port++ {
		calls, err := nc.mheard(port)
		if err != nil {
			if errors.Is(err, errNoSuchPort) {
				continue
			}
			fmt.Printf("port %d: %v\n", port, err)
			continue
		}
		heard[port] = calls
	}

	changes := 0
	located := map[string]int{}
	for _, call := range sortedCalls(wanted) {
		on := portsHearing(heard, call)

		switch len(on) {
		case 0:
			fmt.Printf("%-9s not heard on any configured port - leaving it alone\n", call)
			continue
		case 1:
			// good
		default:
			// A point-to-point link should only ever hear its own neighbour.
			// Locking the wrong one is worse than locking none, so stop.
			fmt.Printf("%-9s heard on ports %v - ambiguous, not locking\n", call, on)
			continue
		}

		port := on[0]
		located[call] = port
		configured := wanted[call].Port
		if port != configured {
			fmt.Printf("%-9s heard on port %d, but node.conf puts it on port %d\n",
				call, port, configured)
		}

		// Drop a lock that points somewhere the neighbour demonstrably is not.
		// Only ever done when it has been positively located elsewhere, so a
		// neighbour that is merely quiet keeps its route.
		for _, r := range existing {
			if r.Callsign == call && r.Locked && r.Port != port {
				fmt.Printf("%-9s unlocking stale route on port %d\n", call, r.Port)
				if !dryRun {
					if err := nc.unlock(call, r.Port); err != nil {
						return fmt.Errorf("unlocking %s on port %d: %w", call, r.Port, err)
					}
				}
				changes++
			}
		}

		if cur, ok := find(existing, call, port); ok && cur.Locked && cur.Quality == quality {
			if verbose {
				fmt.Printf("%-9s already locked on port %d at quality %d\n", call, port, quality)
			}
			continue
		}

		fmt.Printf("%-9s locking on port %d at quality %d\n", call, port, quality)
		if !dryRun {
			if err := nc.lock(call, port, quality); err != nil {
				return fmt.Errorf("locking %s on port %d: %w", call, port, err)
			}
		}
		changes++
	}

	if changes > 0 && !dryRun {
		// Persist, so the locks survive a restart. LinBPQ is built with
		// AUTOSAVE=0 and only writes BPQNODES.dat on this command.
		if err := nc.saveNodes(); err != nil {
			return fmt.Errorf("saving the node table: %w", err)
		}
	}

	assoc := buildAssociation(wanted, located, existing)

	frackChanges, err := applyFrack(nc, assoc, dryRun)
	if err != nil {
		return err
	}
	changes += frackChanges

	// A failure here is reported but does not fail the run: the locks and
	// FRACKs above are what keep the links working; the file only feeds TINFO.
	if statePath != "" && !dryRun {
		if err := writeState(statePath, assoc, time.Now()); err != nil {
			fmt.Printf("could not write %s: %v\n", statePath, err)
		}
	}

	switch {
	case changes == 0:
		fmt.Println("no changes needed")
	case dryRun:
		fmt.Printf("%d change(s) needed; nothing sent (--dry-run)\n", changes)
	default:
		fmt.Printf("%d change(s) applied\n", changes)
	}
	return nil
}

// buildAssociation works out which configured neighbour is on which RF port:
// the port it was heard on this run, or failing that the port its route is
// still locked to. A port is only ever given to one neighbour, and one that
// was heard wins over one that is only remembered.
func buildAssociation(wanted map[string]neighbour, located map[string]int, existing []route) []association {
	byPort := map[int]association{}

	for call, port := range located {
		byPort[port] = association{Port: port, Call: call, FrackMs: wanted[call].FrackMs, Source: "heard"}
	}
	for _, r := range existing {
		n, ok := wanted[r.Callsign]
		if !ok || !r.Locked || r.Port < 1 || r.Port > maxRFPort {
			continue
		}
		if _, heard := located[r.Callsign]; heard {
			continue
		}
		if _, taken := byPort[r.Port]; taken {
			continue
		}
		byPort[r.Port] = association{Port: r.Port, Call: r.Callsign, FrackMs: n.FrackMs, Source: "locked"}
	}

	out := make([]association, 0, len(byPort))
	for _, a := range byPort {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Port < out[j].Port })
	return out
}

// versionLine matches the VERSION command's reply, "Version 6.0.25.38",
// optionally followed by " (64 bit)".
var versionLine = regexp.MustCompile(`Version (\d+)\.(\d+)\.(\d+)\.(\d+)`)

// msPerTickFor returns the length of a FRACK tick for the node's version, from
// the reply to VERSION.
func msPerTickFor(versionReply string) (int, error) {
	m := versionLine.FindStringSubmatch(versionReply)
	if m == nil {
		return 0, fmt.Errorf("unexpected reply to VERSION: %q", trim(clean(versionReply)))
	}
	var v [4]int
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	for i, at := range [4]int{6, 0, 25, 35} {
		if v[i] != at {
			if v[i] > at {
				return 100, nil
			}
			return 333, nil
		}
	}
	return 100, nil
}

// frackTicks converts node.conf's milliseconds into the ticks LinBPQ stores,
// rounding down exactly as cMain.c does for FRACK in bpq32.cfg.
func frackTicks(ms, msPerTick int) (int, error) {
	t := ms / msPerTick
	if t < 1 || t > maxFrackTick {
		return 0, fmt.Errorf("FRACK %d ms is outside what LinBPQ can hold (%d-%d ms)",
			ms, msPerTick, maxFrackTick*msPerTick+msPerTick-1)
	}
	return t, nil
}

// applyFrack sets each associated port's FRACK to its neighbour's value,
// leaving ports that already have it alone. Runtime port values are lost when
// LinBPQ restarts, which is why this runs every time rather than once.
//
// A changed FRACK is used by the next link set up on the port; a link that is
// already up keeps the timer it started with.
func applyFrack(nc *conn, assoc []association, dryRun bool) (int, error) {
	if len(assoc) == 0 {
		return 0, nil
	}
	// Getting the unit wrong would set every FRACK to a third or three times
	// what was asked for, so a node whose version can't be read is left alone.
	out, err := nc.command("VERSION")
	if err != nil {
		return 0, fmt.Errorf("reading the node version: %w", err)
	}
	msPerTick, err := msPerTickFor(out)
	if err != nil {
		fmt.Printf("%v - not setting FRACK\n", err)
		return 0, nil
	}

	changes := 0
	for _, a := range assoc {
		want, err := frackTicks(a.FrackMs, msPerTick)
		if err != nil {
			fmt.Printf("%-9s %v - leaving port %d's FRACK alone\n", a.Call, err, a.Port)
			continue
		}
		cur, err := nc.portValue("FRACK", a.Port)
		if err != nil {
			return changes, fmt.Errorf("reading FRACK on port %d: %w", a.Port, err)
		}
		if cur == want {
			continue
		}
		fmt.Printf("%-9s setting FRACK on port %d to %d ms (was %d ms)\n",
			a.Call, a.Port, want*msPerTick, cur*msPerTick)
		if !dryRun {
			if err := nc.setPortValue("FRACK", a.Port, want); err != nil {
				return changes, fmt.Errorf("setting FRACK on port %d: %w", a.Port, err)
			}
		}
		changes++
	}
	return changes, nil
}

// formatState renders the association for the state file: a comment header,
// then one tab-separated line per port - port, neighbour, FRACK in ms, and
// whether it was heard this run or is remembered from a locked route.
func formatState(assoc []association, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# tarpn-npa port/neighbour association, %s\n", now.UTC().Format(time.RFC3339))
	b.WriteString("# port\tneighbour\tfrack_ms\tsource\n")
	for _, a := range assoc {
		fmt.Fprintf(&b, "%d\t%s\t%d\t%s\n", a.Port, a.Call, a.FrackMs, a.Source)
	}
	return b.String()
}

// writeState replaces the state file in one step, so a reader never sees it
// half written.
func writeState(path string, assoc []association, now time.Time) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(formatState(assoc, now)), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ---------------------------------------------------------------------------
// node.conf
// ---------------------------------------------------------------------------

// slotPorts maps the NinoTNC slot letters to the LinBPQ port numbers the
// generated config assigns them.
var slotPorts = []struct {
	Slot string
	Port int
}{
	{"A", 1}, {"B", 2}, {"C", 3}, {"D", 4}, {"E", 5},
	{"F", 6}, {"G", 7}, {"H", 8}, {"I", 9}, {"J", 10},
}

// readNeighbours returns each neighbour node.conf names, with the port its slot
// generates and its FRACK. The port is advisory: it is reported when it
// disagrees with reality, but the lock and FRACK follow what was heard.
func readNeighbours(path string) (map[string]neighbour, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	defer f.Close()

	conf := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		conf[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}

	out := map[string]neighbour{}
	add := func(prefix string, port int) {
		call := strings.ToUpper(strings.TrimSpace(conf[prefix+"NEIGHBOR"]))
		if call == "" || !validCall(call) {
			return
		}
		// Same default as the config generator uses for an unset FRACK.
		frack := defaultFrackMs
		if v, err := strconv.Atoi(conf[prefix+"FRACK"]); err == nil && v > 0 {
			frack = v
		}
		out[call] = neighbour{Port: port, FrackMs: frack}
	}

	for _, s := range slotPorts {
		add("PORT_"+s.Slot+"_", s.Port)
	}
	for _, p := range []int{11, 12} {
		key := fmt.Sprintf("PORT_%d_", p)
		if !isTrue(conf[key+"ENABLED"]) {
			continue
		}
		add(key, p)
	}
	return out, nil
}

func isTrue(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "yes", "on", "1":
		return true
	}
	return false
}

var callRe = regexp.MustCompile(`^[A-Z0-9]{3,7}(-[0-9]{1,2})?$`)

func validCall(s string) bool { return callRe.MatchString(s) }

// ---------------------------------------------------------------------------
// Talking to the node
// ---------------------------------------------------------------------------

func dial(addr string, verbose bool) (*conn, error) {
	c, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		return nil, fmt.Errorf("connecting to %s: %w (is the node running?)", addr, err)
	}
	nc := &conn{c: c, r: bufio.NewReader(c), verbose: verbose}

	// Welcome banner, then a blank line to draw a clean login prompt.
	if _, err := nc.read(); err != nil {
		nc.close()
		return nil, fmt.Errorf("reading the welcome message: %w", err)
	}
	if err := nc.write("\r"); err != nil {
		nc.close()
		return nil, err
	}
	prompt, err := nc.read()
	if err != nil {
		nc.close()
		return nil, fmt.Errorf("reading the login prompt: %w", err)
	}

	// The prompt is the operator callsign followed by a colon, which is also
	// the username the generated config expects.
	call := callsignFromPrompt(prompt)
	if call == "" {
		nc.close()
		return nil, fmt.Errorf("could not read a callsign from the login prompt %q", clean(prompt))
	}
	nc.callsign = call

	var last string
	for _, step := range []string{call, "p", "password"} {
		if err := nc.write(step + "\r"); err != nil {
			nc.close()
			return nil, err
		}
		reply, err := nc.read()
		if err != nil {
			nc.close()
			return nil, fmt.Errorf("during login: %w", err)
		}
		last = reply
	}

	// "password" with no argument authorises outright when the telnet user
	// carries the SYSOP flag (PWDCMD short-circuits on Secure_Session). If it
	// did not, the node answers with a five-number challenge instead, and the
	// route commands below would be refused.
	//
	// Check we actually got in. A rejected username is not reported as an
	// error by the node - it just prompts again - so without this the whole
	// run carries on feeding commands to a login prompt, parses nothing out of
	// the replies, and reports "no changes needed" as though all were well.
	if !strings.Contains(clean(last), "}") {
		nc.close()
		return nil, fmt.Errorf("logged in as %q but the node did not give a command prompt; "+
			"last reply was %q\n\tthe telnet username is matched case-sensitively, so it must "+
			"match the USER line in bpq32.cfg exactly", call, trim(clean(last)))
	}
	return nc, nil
}

func callsignFromPrompt(prompt string) string {
	cleaned := clean(prompt)
	i := strings.Index(cleaned, ":")
	if i < 0 {
		return ""
	}
	fields := strings.Fields(cleaned[:i])
	if len(fields) == 0 {
		return ""
	}
	call := fields[len(fields)-1]

	// Returned exactly as the node printed it, NOT upper-cased. The telnet
	// server compares the username with strcmp (TelnetV6.c), so the match is
	// case-sensitive, and the generated config writes the operator callsign in
	// lower case in both LOGINPROMPT and USER. Sending "WA2M" against
	// "USER=wa2m" is simply a failed login - and a failed login is quiet,
	// because everything sent afterwards is read as another username attempt
	// until the fifth one makes the node hang up.
	if !validCall(strings.ToUpper(call)) {
		return ""
	}
	return call
}

// trim collapses a node reply to something short enough for an error message.
func trim(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 120 {
		s = s[:120] + "..."
	}
	return s
}

func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || (r >= ' ' && r <= '~') {
			return r
		}
		return -1
	}, s)
}

func (nc *conn) write(s string) error {
	if nc.verbose {
		fmt.Printf("  -> %s\n", strings.TrimSpace(s))
	}
	nc.c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := nc.c.Write([]byte(s))
	return err
}

// read collects output until the node goes quiet. The node does not send a
// distinctive end-of-reply marker, so a short idle gap is the terminator.
func (nc *conn) read() (string, error) {
	nc.c.SetReadDeadline(time.Now().Add(3 * time.Second))

	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := nc.c.Read(buf)
		if n > 0 {
			b.Write(buf[:n])
		}
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				break
			}
			if b.Len() > 0 {
				break
			}
			return "", err
		}
		// Let the rest of a split reply arrive before deciding it has ended.
		nc.c.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
	}
	out := b.String()
	if nc.verbose {
		fmt.Printf("  <- %s\n", strings.TrimSpace(clean(out)))
	}
	return out, nil
}

func (nc *conn) command(cmd string) (string, error) {
	if err := nc.write(cmd + "\r"); err != nil {
		return "", err
	}
	return nc.read()
}

func (nc *conn) close() {
	nc.write("BYE\r")
	nc.c.Close()
}

// ---------------------------------------------------------------------------
// Commands
// ---------------------------------------------------------------------------

// routeLine matches the non-verbose ROUTES output, which DisplayRoute writes as
//
//	"%s %d %s %d %d%s\r"  - active, port, callsign, quality, nodes, locked
//
// where locked is "", "!" (by config), "!!" (by sysop) or "!!!" (both).
var routeLine = regexp.MustCompile(`^\s*>?\s*(\d+)\s+([A-Z0-9-]+)\s+(\d+)\s+(\d+)\s*(!*)\s*$`)

func (nc *conn) routes() ([]route, error) {
	out, err := nc.command("ROUTES")
	if err != nil {
		return nil, err
	}
	return parseRoutes(out), nil
}

func parseRoutes(out string) []route {
	var rs []route
	for _, line := range lines(out) {
		m := routeLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		port, _ := strconv.Atoi(m[1])
		qual, _ := strconv.Atoi(m[3])
		nodes, _ := strconv.Atoi(m[4])
		rs = append(rs, route{
			Port:     port,
			Callsign: m[2],
			Quality:  qual,
			Nodes:    nodes,
			Locked:   m[5] != "",
		})
	}
	return rs
}

// mheard returns the set of callsigns heard on a port. Entries are written as
//
//	"%-10s %s %s\r"  - callsign, timestamp, digipeater list
//
// under a "Heard List for Port N" header.
func (nc *conn) mheard(port int) (map[string]bool, error) {
	out, err := nc.command(fmt.Sprintf("MH %d", port))
	if err != nil {
		return nil, err
	}
	if strings.Contains(out, "MHEARD not enabled") {
		return nil, fmt.Errorf("MHEARD is not enabled on this port")
	}
	if strings.Contains(out, "Invalid Port") {
		return nil, errNoSuchPort
	}
	// An empty heard list still carries the header, so a reply without one is
	// not "nothing heard" - it means we are not talking to the node the way we
	// think we are, and silently reporting no neighbours would hide that.
	if !strings.Contains(out, "Heard List") && !strings.Contains(out, "MHeard List") {
		return nil, fmt.Errorf("unexpected reply to MH: %q", trim(clean(out)))
	}
	return parseMHeard(out), nil
}

func parseMHeard(out string) map[string]bool {
	calls := map[string]bool{}
	for _, line := range lines(out) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		// The node prefixes its reply with an "ALIAS:CALL}" prompt, and the
		// list itself carries a header line.
		if strings.Contains(line, "Heard List") {
			continue
		}
		// A digipeated entry carries a trailing '*' on the callsign.
		call := strings.ToUpper(strings.TrimSuffix(fields[0], "*"))
		if validCall(call) {
			calls[call] = true
		}
	}
	return calls
}

// lines splits node output into trimmed lines. The node terminates lines with
// a bare CR, but replies can arrive with CRLF depending on the telnet path, so
// both are normalised here rather than at each call site.
func lines(s string) []string {
	s = clean(s)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// lock sets the quality and turns the locked flag on. The flag is a toggle, so
// this is only ever sent for a route that is not already locked.
func (nc *conn) lock(call string, port, quality int) error {
	_, err := nc.command(fmt.Sprintf("ROUTES %s %d %d !", call, port, quality))
	return err
}

// unlock toggles the locked flag back off, leaving the route in place.
func (nc *conn) unlock(call string, port int) error {
	_, err := nc.command(fmt.Sprintf("ROUTES %s %d !", call, port))
	return err
}

// portValueLine matches PORTVAL's reply, which is the parameter name followed
// by " %d" when reading, or " was %d now %d" when setting.
var portValueLine = regexp.MustCompile(`\b([A-Z]+)\s+(?:was\s+\d+\s+now\s+)?(\d+)\s*$`)

// parsePortValue pulls the current value of a port parameter out of the reply
// to "<PARAM> <port>".
func parsePortValue(out, param string) (int, error) {
	if strings.Contains(out, "Invalid Port") {
		return 0, errNoSuchPort
	}
	for _, line := range lines(out) {
		m := portValueLine.FindStringSubmatch(line)
		if m == nil || m[1] != param {
			continue
		}
		v, _ := strconv.Atoi(m[2])
		return v, nil
	}
	return 0, fmt.Errorf("unexpected reply to %s: %q", param, trim(clean(out)))
}

// portValue reads a port parameter in LinBPQ's own units.
func (nc *conn) portValue(param string, port int) (int, error) {
	out, err := nc.command(fmt.Sprintf("%s %d", param, port))
	if err != nil {
		return 0, err
	}
	return parsePortValue(out, param)
}

// setPortValue sets a port parameter and checks the node took it.
func (nc *conn) setPortValue(param string, port, value int) error {
	out, err := nc.command(fmt.Sprintf("%s %d %d", param, port, value))
	if err != nil {
		return err
	}
	got, err := parsePortValue(out, param)
	if err != nil {
		return err
	}
	if got != value {
		return fmt.Errorf("node reports %s %d after setting %d", param, got, value)
	}
	return nil
}

func (nc *conn) saveNodes() error {
	_, err := nc.command("SAVENODES")
	return err
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func portsHearing(heard map[int]map[string]bool, call string) []int {
	var on []int
	for port, calls := range heard {
		if port == telnetPort {
			continue
		}
		if calls[call] {
			on = append(on, port)
		}
	}
	sort.Ints(on)
	return on
}

func find(rs []route, call string, port int) (route, bool) {
	for _, r := range rs {
		if r.Callsign == call && r.Port == port {
			return r, true
		}
	}
	return route{}, false
}

func sortedCalls(m map[string]neighbour) []string {
	out := make([]string, 0, len(m))
	for c := range m {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}
