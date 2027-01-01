package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"
)

func TestScanScheduleDue(t *testing.T) {
	tests := []struct {
		name     string
		schedule scanSchedule
		now      time.Time
		want     bool
	}{
		{
			name:     "weekly after scheduled time",
			schedule: scanSchedule{Frequency: "weekly", Time: "03:00", Weekday: 1},
			now:      time.Date(2025, time.January, 5, 3, 0, 0, 0, time.Local),
			want:     true,
		},
		{
			name:     "weekly before scheduled time",
			schedule: scanSchedule{Frequency: "weekly", Time: "03:00", Weekday: 1},
			now:      time.Date(2025, time.January, 5, 2, 59, 0, 0, time.Local),
			want:     false,
		},
		{
			name:     "monthly last day in short month",
			schedule: scanSchedule{Frequency: "monthly", Time: "03:00", Monthday: 31},
			now:      time.Date(2025, time.February, 28, 3, 1, 0, 0, time.Local),
			want:     true,
		},
		{
			name:     "reject daily recurrence",
			schedule: scanSchedule{Frequency: "daily", Time: "03:00"},
			now:      time.Date(2025, time.January, 5, 4, 0, 0, 0, time.Local),
			want:     false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := test.schedule.due(test.now); got != test.want {
				t.Fatalf("due() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestSectionAssemblerContinuesSplitSection(t *testing.T) {
	assembler := &sectionAssembler{}
	var sections [][]byte
	emit := func(section []byte) {
		sections = append(sections, append([]byte(nil), section...))
	}

	assembler.push([]byte{0, 0x70, 0x30}, true, emit)
	assembler.push([]byte{0x01, 0xaa}, false, emit)

	if len(sections) != 1 || !bytes.Equal(sections[0], []byte{0x70, 0x30, 0x01, 0xaa}) {
		t.Fatalf("assembled sections = %v, want one complete section", sections)
	}
}

func TestMJDTimeUsesBroadcastUTC(t *testing.T) {
	const mjdUnixEpochOffset = 40587
	now := time.Date(2025, time.February, 28, 21, 45, 0, 0, time.UTC)
	mjd := int(now.Unix()/86400) + mjdUnixEpochOffset
	got := mjdTime([]byte{
		byte(mjd >> 8), byte(mjd), 0x21, 0x45, 0x00,
	})
	if !got.Equal(now) {
		t.Fatalf("mjdTime() = %s, want %s", got, now)
	}
}

func TestStatusRouteReturnsNoTunerAndEmptyChannelList(t *testing.T) {
	s := &server{
		lastStatus: "No tuner available.",
		scanStatus: "No scan has run yet.",
	}
	response := httptest.NewRecorder()
	s.handleStatus(response, httptest.NewRequest("GET", "/status.json", nil))

	var status struct {
		Message  string    `json:"message"`
		Channels []channel `json:"channels"`
		Tuners   []any     `json:"tuners"`
		Streams  int       `json:"streams"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status response: %v", err)
	}
	if status.Message != "No tuner available." || status.Channels == nil ||
		len(status.Channels) != 0 || status.Tuners == nil || len(status.Tuners) != 0 ||
		status.Streams != 0 {
		t.Fatalf("unexpected no-tuner status: %+v", status)
	}
}

func TestTSProcessorFiltersServicesFromSharedMultiplex(t *testing.T) {
	processor := newTSProcessor()
	processor.filters[10] = &serviceFilter{
		pids:     map[int]bool{100: true, 101: true},
		pat:      makeSinglePAT(1, 10, 100),
		patCount: 100,
	}
	processor.filters[20] = &serviceFilter{
		pids:     map[int]bool{200: true, 201: true},
		pat:      makeSinglePAT(1, 20, 200),
		patCount: 100,
	}

	input := append(tsPacket(0), tsPacket(100)...)
	input = append(input, tsPacket(101)...)
	input = append(input, tsPacket(200)...)
	input = append(input, tsPacket(201)...)
	outputs, _ := processor.Feed(input)

	assertOutputPIDs(t, outputs[10], []int{100, 101})
	assertOutputPIDs(t, outputs[20], []int{200, 201})
	if !bytes.Equal(outputs[10][:188], processor.filters[10].pat) ||
		!bytes.Equal(outputs[20][:188], processor.filters[20].pat) {
		t.Fatal("each service must receive its own single-service PAT")
	}
}

func tsPacket(pid int) []byte {
	packet := bytes.Repeat([]byte{0xff}, 188)
	packet[0] = 0x47
	packet[1] = byte(pid >> 8)
	packet[2] = byte(pid)
	packet[3] = 0x10
	return packet
}

func assertOutputPIDs(t *testing.T, data []byte, want []int) {
	t.Helper()
	if len(data)%188 != 0 {
		t.Fatalf("output length %d is not packet-aligned", len(data))
	}
	var got []int
	for offset := 0; offset < len(data); offset += 188 {
		packet := data[offset : offset+188]
		if packet[0] != 0x47 {
			t.Fatalf("packet at offset %d has no sync byte", offset)
		}
		pid := int(packet[1]&0x1f)<<8 | int(packet[2])
		if pid != 0 {
			got = append(got, pid)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("output PIDs = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("output PIDs = %v, want %v", got, want)
		}
	}
}
