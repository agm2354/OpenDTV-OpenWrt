package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

type streamSubscriber struct {
	serviceID int
	data      chan []byte
}

type muxWorker struct {
	deviceIndex  int
	frequency    int
	cmd          *exec.Cmd
	reader       io.ReadCloser
	statusReader io.ReadCloser
	mu           sync.Mutex
	nextID       uint64
	subscribers  map[uint64]streamSubscriber
	done         bool
	finished     chan struct{}
	lastUsed     time.Time
	onSignal     func(string)
	onEvents     func([]event)
	onDone       func(error)
}

func startMux(device *tuner, frequency int, onDone func(error)) (*muxWorker, error) {
	cmd := exec.Command("stick-cli", "tune", strconv.Itoa(frequency), "-o", "-")
	cmd.Env = append(os.Environ(), fmt.Sprintf("STICK_DEVICE_INDEX=%d", device.index))
	reader, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	statusReader, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	worker := &muxWorker{
		deviceIndex:  device.index,
		frequency:    frequency,
		cmd:          cmd,
		reader:       reader,
		statusReader: statusReader,
		subscribers:  make(map[uint64]streamSubscriber),
		finished:     make(chan struct{}),
		lastUsed:     time.Now(),
		onDone:       onDone,
	}
	return worker, nil
}

func (w *muxWorker) add(serviceID int) (<-chan []byte, func(), error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done {
		return nil, nil, errors.New("tuner stream ended")
	}
	w.nextID++
	id := w.nextID
	sub := streamSubscriber{serviceID: serviceID, data: make(chan []byte, 16)}
	w.subscribers[id] = sub
	w.lastUsed = time.Now()
	var once sync.Once
	remove := func() {
		once.Do(func() {
			w.mu.Lock()
			if current, ok := w.subscribers[id]; ok {
				delete(w.subscribers, id)
				close(current.data)
			}
			w.lastUsed = time.Now()
			w.mu.Unlock()
		})
	}
	return sub.data, remove, nil
}

func (w *muxWorker) isDone() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.done
}

func (w *muxWorker) subscriberCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.subscribers)
}

func (w *muxWorker) run() {
	var runErr error
	idleStop := false
	defer func() {
		w.mu.Lock()
		w.done = true
		for id, sub := range w.subscribers {
			delete(w.subscribers, id)
			close(sub.data)
		}
		w.mu.Unlock()
		close(w.finished)
		if w.onDone != nil {
			w.onDone(runErr)
		}
	}()
	idle := time.NewTicker(time.Second)
	defer idle.Stop()
	readDone := make(chan error, 1)
	go func() {
		processor := newTSProcessor()
		readDone <- processor.Read(w.reader, func(outputs map[int][]byte, events []event) {
			if w.onEvents != nil && len(events) != 0 {
				w.onEvents(events)
			}
			w.publish(outputs)
		})
	}()
	statusDone := make(chan struct{})
	go func() {
		defer close(statusDone)
		reader := bufio.NewReader(w.statusReader)
		for {
			line, err := reader.ReadString('\r')
			if status := strings.TrimSpace(line); status != "" && w.onSignal != nil {
				w.onSignal(status)
			}
			if err != nil {
				return
			}
		}
	}()
	for {
		select {
		case readErr := <-readDone:
			waitErr := w.cmd.Wait()
			if !idleStop && waitErr != nil {
				runErr = waitErr
			} else if !idleStop && readErr != nil {
				runErr = readErr
			} else if !idleStop {
				runErr = errors.New("tuner stream ended unexpectedly")
			}
			<-statusDone
			return
		case <-idle.C:
			w.mu.Lock()
			emptyTooLong := len(w.subscribers) == 0 && time.Since(w.lastUsed) > 3*time.Second
			w.mu.Unlock()
			if emptyTooLong {
				if w.cmd.Process != nil {
					idleStop = true
					_ = w.cmd.Process.Kill()
				}
			}
		}
	}
}

func (w *muxWorker) publish(outputs map[int][]byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	for id, sub := range w.subscribers {
		data := outputs[sub.serviceID]
		if len(data) == 0 {
			continue
		}
		select {
		case sub.data <- data:
			w.lastUsed = now
		default:
			delete(w.subscribers, id)
			close(sub.data)
		}
	}
}

type serviceFilter struct {
	pmtPID   int
	pcrPID   int
	pids     map[int]bool
	pat      []byte
	patCount int
	patCC    byte
}

type tsProcessor struct {
	carry    []byte
	sections map[int]*sectionAssembler
	pmtBySID map[int]int
	filters  map[int]*serviceFilter
	tsID     int
	events   map[string]event
}

func newTSProcessor() *tsProcessor {
	return &tsProcessor{
		sections: make(map[int]*sectionAssembler),
		pmtBySID: make(map[int]int),
		filters:  make(map[int]*serviceFilter),
		events:   make(map[string]event),
	}
}

func (p *tsProcessor) Read(reader io.Reader, emit func(map[int][]byte, []event)) error {
	buffer := make([]byte, 64*1024)
	for {
		count, err := reader.Read(buffer)
		if count > 0 {
			outputs, events := p.Feed(buffer[:count])
			if emit != nil {
				emit(outputs, events)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func (p *tsProcessor) Feed(data []byte) (map[int][]byte, []event) {
	p.carry = append(p.carry, data...)
	outputs := make(map[int][]byte)
	var found []event
	offset := 0
	for len(p.carry)-offset >= 188 {
		if p.carry[offset] != 0x47 || len(p.carry)-offset >= 376 && p.carry[offset+188] != 0x47 {
			offset++
			continue
		}
		packet := p.carry[offset : offset+188]
		p.processPacket(packet, outputs, &found)
		offset += 188
	}
	p.carry = append(p.carry[:0], p.carry[offset:]...)
	return outputs, found
}

func (p *tsProcessor) processPacket(packet []byte, outputs map[int][]byte, found *[]event) {
	pid := int(packet[1]&0x1f)<<8 | int(packet[2])
	if packet[1]&0x80 != 0 {
		return
	}
	payloadOffset := 4
	adaptation := (packet[3] >> 4) & 3
	if adaptation&2 != 0 {
		payloadOffset += 1 + int(packet[4])
	}
	if adaptation&1 != 0 && payloadOffset < 188 {
		pusi := packet[1]&0x40 != 0
		if pid == 0 || pid == 0x12 || p.pmtPID(pid) {
			assembler := p.sections[pid]
			if assembler == nil {
				assembler = &sectionAssembler{}
				p.sections[pid] = assembler
			}
			assembler.push(packet[payloadOffset:], pusi, func(section []byte) {
				p.section(pid, section, found)
			})
		}
	}
	active := make([]int, 0, len(p.filters))
	for sid := range p.filters {
		active = append(active, sid)
	}
	for _, sid := range active {
		filter := p.filters[sid]
		if pid == 0 {
			if filter.pat != nil && filter.patCount >= 100 {
				pat := append([]byte(nil), filter.pat...)
				pat[3] = 0x10 | filter.patCC&0x0f
				filter.patCC++
				outputs[sid] = append(outputs[sid], pat...)
				filter.patCount = 0
			}
			continue
		}
		if !filter.pids[pid] {
			continue
		}
		outputs[sid] = append(outputs[sid], packet...)
		filter.patCount++
	}
}

func (p *tsProcessor) pmtPID(pid int) bool {
	for _, value := range p.pmtBySID {
		if value == pid {
			return true
		}
	}
	return false
}

func (p *tsProcessor) section(pid int, data []byte, found *[]event) {
	if len(data) < 8 {
		return
	}
	switch data[0] {
	case 0x00:
		if pid != 0 || len(data) < 12 {
			return
		}
		p.tsID = int(data[3])<<8 | int(data[4])
		for offset := 8; offset+4 <= len(data)-4; offset += 4 {
			sid := int(data[offset])<<8 | int(data[offset+1])
			pmt := int(data[offset+2]&0x1f)<<8 | int(data[offset+3])
			if sid != 0 {
				p.pmtBySID[sid] = pmt
			}
		}
	case 0x02:
		if len(data) < 16 {
			return
		}
		sid := int(data[3])<<8 | int(data[4])
		if p.pmtBySID[sid] != pid {
			return
		}
		pcr := int(data[8]&0x1f)<<8 | int(data[9])
		infoLength := int(data[10]&0x0f)<<8 | int(data[11])
		offset := 12 + infoLength
		pids := map[int]bool{pid: true, pcr: true}
		for offset+5 <= len(data)-4 {
			streamType := data[offset]
			streamPID := int(data[offset+1]&0x1f)<<8 | int(data[offset+2])
			esLength := int(data[offset+3]&0x0f)<<8 | int(data[offset+4])
			if streamType == 0x01 || streamType == 0x02 || streamType == 0x10 ||
				streamType == 0x1b || streamType == 0x24 || streamType == 0x03 ||
				streamType == 0x04 || streamType == 0x0f || streamType == 0x11 ||
				streamType == 0x81 {
				pids[streamPID] = true
			}
			offset += 5 + esLength
		}
		filter := p.filters[sid]
		if filter == nil {
			filter = &serviceFilter{}
			p.filters[sid] = filter
		}
		filter.pmtPID = pid
		filter.pcrPID = pcr
		filter.pids = pids
		filter.pat = makeSinglePAT(p.tsID, sid, pid)
	case 0x4e, 0x50, 0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a, 0x5b, 0x5c, 0x5d, 0x5e, 0x5f:
		if pid == 0x12 {
			*found = append(*found, parseEIT(data)...)
		}
	}
}

func makeSinglePAT(tsID, serviceID, pmtPID int) []byte {
	section := make([]byte, 16)
	section[0], section[1], section[2] = 0x00, 0xb0, 13
	section[3], section[4] = byte(tsID>>8), byte(tsID)
	section[5] = 0xc1
	section[8], section[9] = byte(serviceID>>8), byte(serviceID)
	section[10] = 0xe0 | byte(pmtPID>>8)&0x1f
	section[11] = byte(pmtPID)
	crc := mpegCRC(section[:12])
	section[12], section[13], section[14], section[15] = byte(crc>>24), byte(crc>>16), byte(crc>>8), byte(crc)
	packet := make([]byte, 188)
	for index := range packet {
		packet[index] = 0xff
	}
	packet[0], packet[1], packet[2], packet[3], packet[4] = 0x47, 0x40, 0, 0x10, 0
	copy(packet[5:], section)
	return packet
}

func mpegCRC(data []byte) uint32 {
	crc := uint32(0xffffffff)
	for _, value := range data {
		crc ^= uint32(value) << 24
		for bit := 0; bit < 8; bit++ {
			if crc&0x80000000 != 0 {
				crc = crc<<1 ^ 0x04c11db7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

func parseEIT(section []byte) []event {
	sid := int(section[3])<<8 | int(section[4])
	end := len(section) - 4
	var result []event
	for offset := 14; offset+12 <= end; {
		id := int(section[offset])<<8 | int(section[offset+1])
		start := mjdTime(section[offset+2 : offset+7])
		duration := decodeBCD(section[offset+7])*3600 + decodeBCD(section[offset+8])*60 + decodeBCD(section[offset+9])
		descriptorEnd := offset + 12 + (int(section[offset+10]&0x0f)<<8 | int(section[offset+11]))
		if descriptorEnd > end {
			descriptorEnd = end
		}
		name, description := "", ""
		for descriptor := offset + 12; descriptor+2 <= descriptorEnd; {
			tag, length := section[descriptor], int(section[descriptor+1])
			next := descriptor + 2 + length
			if next > descriptorEnd {
				break
			}
			if tag == 0x4d && length >= 5 {
				body := section[descriptor+2 : next]
				nameLength := int(body[3])
				if 4+nameLength < len(body) {
					name = decodeBroadcastText(body[4 : 4+nameLength])
					textLengthOffset := 4 + nameLength
					textLength := int(body[textLengthOffset])
					if textLengthOffset+1+textLength <= len(body) {
						description = decodeBroadcastText(body[textLengthOffset+1 : textLengthOffset+1+textLength])
					}
				}
			}
			descriptor = next
		}
		if !start.IsZero() {
			result = append(result, event{
				ServiceID: sid, EventID: id, Name: name, Text: description,
				Start: start, Duration: duration,
			})
		}
		if descriptorEnd <= offset {
			break
		}
		offset = descriptorEnd
	}
	return result
}

func mjdTime(data []byte) time.Time {
	if len(data) < 5 || data[0] == 0xff && data[1] == 0xff {
		return time.Time{}
	}
	mjd := int(data[0])<<8 | int(data[1])
	date := time.Unix(int64(mjd-40587)*86400, 0).UTC()
	return time.Date(date.Year(), date.Month(), date.Day(),
		decodeBCD(data[2]), decodeBCD(data[3]), decodeBCD(data[4]), 0, time.UTC)
}

func decodeBCD(value byte) int {
	return int(value>>4)*10 + int(value&0x0f)
}

func decodeBroadcastText(data []byte) string {
	var out strings.Builder
	for offset := 0; offset < len(data); offset++ {
		value := data[offset]
		switch {
		case value == 0x1b:
			offset++
			for offset < len(data) && data[offset] >= 0x24 && data[offset] <= 0x2f {
				offset++
			}
		case value >= 0x20 && value <= 0x7e:
			out.WriteByte(value)
		case value >= 0xa0:
			switch value {
			case 0xa4:
				out.WriteRune('€')
			case 0xa6:
				out.WriteRune('Š')
			case 0xa8:
				out.WriteRune('š')
			case 0xb4:
				out.WriteRune('Ž')
			case 0xb8:
				out.WriteRune('ž')
			case 0xbc:
				out.WriteRune('Œ')
			case 0xbd:
				out.WriteRune('œ')
			case 0xbe:
				out.WriteRune('Ÿ')
			default:
				out.WriteRune(rune(value))
			}
		case value == '\r' || value == '\n':
			out.WriteByte(' ')
		}
	}
	return strings.Join(strings.Fields(out.String()), " ")
}

type sectionAssembler struct {
	buffer []byte
	need   int
}

func (a *sectionAssembler) push(payload []byte, pusi bool, emit func([]byte)) {
	if pusi {
		if len(payload) == 0 {
			return
		}
		pointer := int(payload[0])
		payload = payload[1:]
		if pointer > len(payload) {
			a.buffer, a.need = nil, 0
			return
		}
		if len(a.buffer) != 0 && pointer != 0 {
			a.consume(payload[:pointer], emit)
		}
		a.buffer, a.need = nil, 0
		a.consume(payload[pointer:], emit)
		return
	}
	if len(a.buffer) != 0 {
		a.consume(payload, emit)
	}
}

func (a *sectionAssembler) consume(data []byte, emit func([]byte)) {
	for len(data) != 0 {
		if a.need == 0 {
			if len(a.buffer) == 0 {
				if data[0] == 0xff {
					return
				}
			}
			take := minInt(3-len(a.buffer), len(data))
			a.buffer = append(a.buffer, data[:take]...)
			data = data[take:]
			if len(a.buffer) < 3 {
				return
			}
			a.need = 3 + (int(a.buffer[1]&0x0f) << 8) + int(a.buffer[2])
			if a.need < 4 || a.need > 4096 {
				a.buffer, a.need = nil, 0
				return
			}
		} else {
			take := minInt(a.need-len(a.buffer), len(data))
			a.buffer = append(a.buffer, data[:take]...)
			data = data[take:]
			if len(a.buffer) == a.need {
				section := append([]byte(nil), a.buffer...)
				if section[1]&0x80 == 0 || mpegCRC(section) == 0 {
					emit(section)
				}
				a.buffer, a.need = nil, 0
			} else {
				return
			}
		}
	}
}
