package wire

import (
	"bytes"
	"compress/flate"
	"io"
)

// DictV1 is an immutable, versioned preset DEFLATE dictionary tuned for
// English and amateur radio / TARPN packet chat. Never modify DictV1 in place;
// future revisions must add DictV2 + a new CapDeflateDictV2 capability bit.
var DictV1 = []byte(
	" the and that have with this from they will would there their what about which when make like time just know take people into year your good some could them see other than then now look only come its over think also back after use two how our work first well way even new want because any these give day most us " +
		"Hello! Hey everyone, good morning, good evening, thanks, thank you, sounds good, looks good, working great, let me know, see you, 73 de " +
		"TARPN LinBPQ NinoTNC BPQ32 NetROM AX.25 TNC RF port node link neighbor route quality frack retries paclen baud 300 1200 2400 4800 9600 VHF UHF 2m 70cm 6m " +
		"antenna yagi dipole coax feedline SWR power watts dBm signal noise packet frame beacon CQ QTH QSL QRM QRN copy roger over " +
		"Raspberry Pi Bookworm Bullseye Trixie Linux systemd service config update reboot power supply battery solar backup " +
		"thread reply message sync backlog partition online offline connected disconnected testing test check checking status " +
		"station operator callsign frequency MHz kHz repeater simplex duplex digipeater BBS chat monitor stats " +
		"I'm I've don't can't won't didn't doesn't isn't aren't wasn't weren't it's that's there's here's we're they're you're " +
		"ing tion ment ness able ible ally less full with from into onto over under about after before between through during " +
		"http:// https:// .com .org .net /api/ localhost :8010 :8011 :8080 :8212 " +
		"0123456789 -1 -2 -3 -4 -5 -6 -7 -8 -9 -10 ",
)

func compressDeflate(raw []byte, useDict bool) ([]byte, error) {
	var buf bytes.Buffer
	var (
		w   *flate.Writer
		err error
	)
	if useDict {
		w, err = flate.NewWriterDict(&buf, flate.BestCompression, DictV1)
	} else {
		w, err = flate.NewWriter(&buf, flate.BestCompression)
	}
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(raw); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decompressDeflate(compressed []byte, useDict bool, maxSize int) ([]byte, error) {
	var r io.ReadCloser
	if useDict {
		r = flate.NewReaderDict(bytes.NewReader(compressed), DictV1)
	} else {
		r = flate.NewReader(bytes.NewReader(compressed))
	}
	defer r.Close()
	limited := io.LimitReader(r, int64(maxSize)+1)
	out, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if len(out) > maxSize {
		return nil, ErrFrameTooLarge
	}
	return out, nil
}
