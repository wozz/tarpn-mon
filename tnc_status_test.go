package main

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Status beacons received from bb8's four NinoTNCs on 2026-12-09, with the
// columns TINFO should show. TXD = preamble words (field 0B) * 16000 / baud.
func TestTNCStatusMatchesUpstream(t *testing.T) {
	tests := []struct {
		name   string
		beacon string
		want   string // port, firmware, board, switch, mode, TXD
	}{
		{
			name:   "1200 BFSK, preamble 24 words",
			beacon: "15:43:46R TNC>USB Port=1 <UI C>:=00:3.42=01:=02:4BBDBAEB=03:00000004=04:0000000A=06:000000A0=07:00000000=08:00009875=09:00000000=0A:0000836E=0B:00000018=0C:A732886D=0D:01D59AC2=0E:03DA7F3C=0F:001D5840=10:001C09F5=11:0000015C",
			want:   "1\t3.42\tA4r1\t1010\t1200 BFSK IL2Pc\t320",
		},
		{
			name:   "600 QPSK, below 1000 baud: no TXD",
			beacon: "15:43:28R TNC>USB Port=2 <UI C>:=00:3.42=01:=02:21008B69=03:00000004=04:00000009=06:00000092=07:00000000=08:00003E65=09:00000000=0A:000056CE=0B:00000007=0C:C295D347=0D:0161360D=0E:02283FE6=0F:000AF449=10:000EB2FC=11:00001284",
			want:   "2\t3.42\tA4r1\t1001\t 600 QPSK IL2Pc\t-",
		},
		{
			name:   "1200 BFSK, preamble 25 words",
			beacon: "15:43:31R TNC>USB Port=3 <UI C>:=00:3.42=01:=02:0DB92A64=03:00000004=04:0000000A=06:000000A0=07:00000000=08:000015EB=09:00000000=0A:00001A8F=0B:00000019=0C:C1614CE4=0D:005CB05E=0E:00592572=0F:0003DF50=10:00056DCF=11:00000FF4",
			want:   "3\t3.42\tA4r1\t1010\t1200 BFSK IL2Pc\t333",
		},
		{
			name:   "4800 GFSK, preamble 7 words",
			beacon: "15:43:49R TNC>USB Port=4 <UI C>:=00:3.42=01:=02:002AD21B=03:00000004=04:00000004=06:000000A3=07:00000000=08:0000006E=09:00000000=0A:00000080=0B:00000007=0C:02373EE1=0D:000048A6=0E:0001857C=0F:00001782=10:0000179B=11:00000000",
			want:   "4\t3.42\tA4r1\t0100\t4800 GFSK IL2Pc\t23",
		},
	}

	at := time.Date(2026, 12, 9, 10, 21, 0, 0, time.Local)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tncStatus = map[int]tncStatusEntry{}
			port, data, err := parseTNCData(tt.beacon)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			recordTNCStatus(port, data, at)

			lines := tncStatusLines()
			if len(lines) != 1 {
				t.Fatalf("got %d lines, want 1", len(lines))
			}
			f := strings.Split(lines[0], "\t")
			if f[1] != "12-09 10:21" {
				t.Errorf("time = %q", f[1])
			}
			got := strings.Join(append([]string{f[0]}, f[2:]...), "\t")
			if got != tt.want {
				t.Errorf("got  %q\nwant %q", got, tt.want)
			}
		})
	}
}

func TestTNCModeTable(t *testing.T) {
	for config, want := range map[uint64]string{
		0x00: "9600 GFSK AX25 ",
		0x07: "1200 AFSK IL2P ", // bits 2-3 ignored
		0x13: "2400 DPSK IL2P ",
		0x1E: "4800 GFSK IL2Pc",
		0xB0: "9600 GFSK IL2Pc",
		0xF1: "3600 QPSK IL2Pc",
		0x55: "config 0x55?", // unknown
	} {
		if got := tncModeText(config); got != want {
			t.Errorf("config 0x%02X: got %q, want %q", config, got, want)
		}
	}
}

func TestTNCStatusLinesSortedByPort(t *testing.T) {
	tncStatus = map[int]tncStatusEntry{}
	now := time.Now()
	for _, p := range []int{12, 3, 1} {
		recordTNCStatus(p, &tncData{FirmwareVersion: "3.42", ConfigMode: 0xA3}, now)
	}
	var ports []string
	for _, l := range tncStatusLines() {
		ports = append(ports, strings.SplitN(l, "\t", 2)[0])
	}
	if strings.Join(ports, ",") != "1,3,12" {
		t.Errorf("ports in order %v", ports)
	}
}

func TestTNCStatusHandler(t *testing.T) {
	tncStatus = map[int]tncStatusEntry{}
	rec := httptest.NewRecorder()
	tncStatusHandler(rec, httptest.NewRequest("GET", "/api/tnc", nil))
	if rec.Body.Len() != 0 {
		t.Errorf("empty store should give an empty body, got %q", rec.Body.String())
	}

	recordTNCStatus(4, &tncData{FirmwareVersion: "3.42", BoardID: 4, SwitchPositions: 4, ConfigMode: 0xA3, PreambleWordCount: 50}, time.Now())
	rec = httptest.NewRecorder()
	tncStatusHandler(rec, httptest.NewRequest("GET", "/api/tnc", nil))
	if !strings.HasPrefix(rec.Body.String(), "4\t") || !strings.HasSuffix(rec.Body.String(), "\t166\n") {
		t.Errorf("body %q", rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("content type %q", ct)
	}
}
