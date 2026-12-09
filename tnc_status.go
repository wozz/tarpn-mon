package main

// Latest NinoTNC status per port, decoded the way TARPN's TINFO shows it.
//
// A NinoTNC sends a status beacon (TNC>USB, "=00:3.42=01:...=11:...") about
// once a minute; parseTNCData turns it into a tncData. Here we keep the most
// recent one per port and render the columns of TARPN's TINFO TNC table:
//
//	Date  Time Port AsnNghbr FWver  Board Switch  Baud Modu  FEC   TXD
//	08-17 07:45 p1  NZ2Z-2     3.42  A4r1  0100  >4800 GFSK IL2Pc<  166
//
// Upstream produced that table from rx_tarpnstatapp, a closed-source 32-bit
// binary. The decoding below was recovered by disassembling it
// (ConvertConfigBits and ParseForGetAll) and checked against the values it
// wrote on a live node. Where upstream's behaviour is odd it is kept, and
// noted, so the two read the same.

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// tncMode is one entry of upstream's config-byte table.
type tncMode struct {
	desc string // as TINFO prints it: bit rate, modulation, framing
	baud uint64 // what upstream stores for the TXD calculation
}

// tncModes maps the beacon's config byte (field 06) to the mode text.
//
// Upstream's table, verbatim. Within 0x00-0x1F only bit 4 and the low two
// bits select the mode; bits 2-3 are ignored. Above that only the listed
// values are known. One quirk is reproduced rather than fixed: for
// 0x10/0x14/0x18/0x1C and 0x12/0x16/0x1A/0x1E the stored baud is half the
// rate in the text. The baud only feeds the TXD column.
var tncModes = map[uint64]tncMode{
	0x92: {" 600 QPSK IL2Pc", 600},
	0x93: {"1200 AFSK IL2Pc", 1200},
	0xA0: {"1200 BFSK IL2Pc", 1200},
	0xA2: {"2400 QPSK IL2Pc", 2400},
	0xA3: {"4800 GFSK IL2Pc", 4800},
	0xB0: {"9600 GFSK IL2Pc", 9600},
	0xF1: {"3600 QPSK IL2Pc", 3600},
}

func init() {
	// 0x00-0x1F repeat every four values in each half
	low := [4]tncMode{
		{"9600 GFSK AX25 ", 9600},
		{"9600 GFSK IL2P ", 9600},
		{"1200 AFSK AX25 ", 1200},
		{"1200 AFSK IL2P ", 1200},
	}
	high := [4]tncMode{
		{"9600 GFSK IL2Pc", 4800},
		{"4800 GFSK IL2P ", 4800},
		{"4800 GFSK IL2Pc", 2400},
		{"2400 DPSK IL2P ", 2400},
	}
	for v := uint64(0); v < 0x10; v++ {
		tncModes[v] = low[v%4]
		tncModes[v+0x10] = high[v%4]
	}
}

// tncModeText returns the mode column for a config byte. Upstream printed
// "FW ERROR" for a value it did not know; the raw value is more use to whoever
// is reading it.
func tncModeText(config uint64) string {
	if m, ok := tncModes[config]; ok {
		return m.desc
	}
	return fmt.Sprintf("config 0x%02X?", config)
}

// tncBoardName decodes the board ID (field 03).
func tncBoardName(id uint64) string {
	switch id {
	case 0:
		return "A0A1"
	case 1:
		return "A2"
	case 2:
		return "A3"
	case 3:
		return "A4r0"
	case 4:
		return "A4r1"
	}
	return "????"
}

// tncSwitchBits renders the mode switch (field 04) as four digits, most
// significant first, as they read on the board.
func tncSwitchBits(sw uint64) string {
	return fmt.Sprintf("%04b", sw&0xF)
}

// tncTxDelayMs is the TXD column: the measured preamble (field 0B, in 16-bit
// words) as a key-up delay in milliseconds. Upstream only computed it above
// 1000 baud; below that it printed 0, which reads as "no TX delay". We report
// it as unknown instead.
func tncTxDelayMs(preambleWords uint64, config uint64) (uint64, bool) {
	m, ok := tncModes[config]
	if !ok || m.baud <= 1000 {
		return 0, false
	}
	return preambleWords * 16000 / m.baud, true
}

type tncStatusEntry struct {
	port     int
	received time.Time
	data     *tncData
}

var (
	tncStatusMu sync.Mutex
	tncStatus   = map[int]tncStatusEntry{}
)

// recordTNCStatus keeps the latest status beacon seen for a port.
func recordTNCStatus(port int, data *tncData, at time.Time) {
	tncStatusMu.Lock()
	defer tncStatusMu.Unlock()
	tncStatus[port] = tncStatusEntry{port: port, received: at, data: data}
}

// tncStatusLines renders one line per port, ports in order:
//
//	<port> TAB <MM-DD HH:MM> TAB <firmware> TAB <board> TAB <switch> TAB <mode> TAB <txd ms or ->
//
// This is the interface node commands (TINFO) read, so keep it stable: add
// fields only at the end.
func tncStatusLines() []string {
	tncStatusMu.Lock()
	entries := make([]tncStatusEntry, 0, len(tncStatus))
	for _, e := range tncStatus {
		entries = append(entries, e)
	}
	tncStatusMu.Unlock()

	sort.Slice(entries, func(i, j int) bool { return entries[i].port < entries[j].port })

	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		d := e.data
		txd := "-"
		if ms, ok := tncTxDelayMs(d.PreambleWordCount, d.ConfigMode); ok {
			txd = fmt.Sprint(ms)
		}
		lines = append(lines, strings.Join([]string{
			fmt.Sprint(e.port),
			e.received.Format("01-02 15:04"),
			d.FirmwareVersion,
			tncBoardName(d.BoardID),
			tncSwitchBits(d.SwitchPositions),
			tncModeText(d.ConfigMode),
			txd,
		}, "\t"))
	}
	return lines
}

// tncStatusHandler serves GET /api/tnc: the latest decoded status per port,
// as plain tab-separated text for shell scripts. Empty until the first
// beacon arrives, about a minute after start.
func tncStatusHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	for _, line := range tncStatusLines() {
		fmt.Fprintln(w, line)
	}
}
