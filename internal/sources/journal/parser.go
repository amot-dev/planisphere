// Package journal parses, deduplicates, and ingests Elite Dangerous journal events.
package journal

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"strconv"
	"strings"
	"sync"

	"planisphere/internal/reference"
)

// RelevantEvents is the set of journal event types persisted to journal_events.
var RelevantEvents map[string]bool

// LocationEvents are the events that place the player in a system.
var LocationEvents = EventNames(NewEventSet(EventFSDJump, EventLocation, EventCarrierJump))

// Event is a parsed, persistable journal event.
type Event struct {
	UID           string
	Timestamp     string
	Type          EventType
	Event         string
	Commander     string
	FID           string
	Universe      string
	SystemName    string
	SystemAddress *int64
	BodyID        *int64
	BodyName      string
	StarPos       *reference.Vec3
	SourceFile    string
	Raw           string
}

// commonFields are the identifying fields extracted from any relevant event.
type commonFields struct {
	Timestamp     string          `json:"timestamp"`
	Event         string          `json:"event"`
	Commander     string          `json:"Commander"`
	StarSystem    string          `json:"StarSystem"`
	SystemName    string          `json:"SystemName"`
	Name          string          `json:"Name"`
	SystemAddress *int64          `json:"SystemAddress"`
	BodyID        *int64          `json:"BodyID"`
	Body          json.RawMessage `json:"Body"`
	BodyName      string          `json:"BodyName"`
	StarPos       []float64       `json:"StarPos"`
	JumpType      string          `json:"JumpType"`
	BoostValue    *float64        `json:"BoostValue"`
	ScanType      string          `json:"ScanType"`
	Species       string          `json:"Species"`
	ShipID        *int64          `json:"ShipID"`
	StoreShipID   *int64          `json:"StoreShipID"`
	FID           string          `json:"FID"`
	CarrierID     *int64          `json:"CarrierID"`
	FuelLevel     *float64        `json:"FuelLevel"`
	Total         *int64          `json:"Total"`
	TotalEarnings *int64          `json:"TotalEarnings"`
	MarketID      *int64          `json:"MarketID"`
	BioData       []BioDataItem   `json:"BioData"`
	KillerName    string          `json:"KillerName"`
	KillerShip    string          `json:"KillerShip"`
	Option        string          `json:"Option"`
	Cost          *int64          `json:"Cost"`
	NpcCrewID     *int64          `json:"NpcCrewId"`
	Amount        *int64          `json:"Amount"`
	MusicTrack    string          `json:"MusicTrack"`
}

var (
	eventKey     = []byte(`"event"`)
	timestampKey = []byte(`"timestamp"`)
	utf8BOM      = []byte("\xef\xbb\xbf")
)

func peekJSONStringBytes(line, fieldKey []byte) []byte {
	remaining := bytes.TrimSpace(bytes.TrimPrefix(line, utf8BOM))
	if len(remaining) == 0 || remaining[0] != '{' {
		return nil
	}
	for {
		fieldKeyIndex := bytes.Index(remaining, fieldKey)
		if fieldKeyIndex < 0 {
			return nil
		}
		afterKey := remaining[fieldKeyIndex+len(fieldKey):]
		trimmed := bytes.TrimLeft(afterKey, " \t\r\n")
		if len(trimmed) > 0 && trimmed[0] == ':' {
			valueStart := bytes.TrimLeft(trimmed[1:], " \t\r\n")
			if len(valueStart) == 0 || valueStart[0] != '"' {
				return nil
			}
			valueBody := valueStart[1:]
			quoteEnd := bytes.IndexByte(valueBody, '"')
			if quoteEnd < 0 {
				return nil
			}
			if bytes.IndexByte(valueBody[:quoteEnd], '\\') < 0 {
				return valueBody[:quoteEnd]
			}
			return nil
		}
		remaining = afterKey
	}
}

func peekTimestampBytes(line []byte) []byte {
	return peekJSONStringBytes(line, timestampKey)
}

func parseTwoDigits(tens, ones byte) (int, bool) {
	if tens < '0' || tens > '9' || ones < '0' || ones > '9' {
		return 0, false
	}
	return int(tens-'0')*10 + int(ones-'0'), true
}

func daysInMonth(year, month int) int {
	if month == 2 {
		if year%4 == 0 && (year%100 != 0 || year%400 == 0) {
			return 29
		}
		return 28
	}
	if month == 4 || month == 6 || month == 9 || month == 11 {
		return 30
	}
	return 31
}

func isCanonicalUTCISO(raw []byte) bool {
	if len(raw) != 20 ||
		raw[4] != '-' || raw[7] != '-' || raw[10] != 'T' ||
		raw[13] != ':' || raw[16] != ':' || raw[19] != 'Z' {
		return false
	}
	century, okCentury := parseTwoDigits(raw[0], raw[1])
	yearTail, okYear := parseTwoDigits(raw[2], raw[3])
	month, okMonth := parseTwoDigits(raw[5], raw[6])
	day, okDay := parseTwoDigits(raw[8], raw[9])
	hour, okHour := parseTwoDigits(raw[11], raw[12])
	minute, okMinute := parseTwoDigits(raw[14], raw[15])
	second, okSecond := parseTwoDigits(raw[17], raw[18])
	if !(okCentury && okYear && okMonth && okDay && okHour && okMinute && okSecond) {
		return false
	}
	return month >= 1 && month <= 12 &&
		day >= 1 && day <= daysInMonth(century*100+yearTail, month) &&
		hour <= 23 && minute <= 59 && second <= 59
}

func advanceCanonicalOrNormalizedTimestamp(current string, hasCurrent bool, line []byte) (string, bool) {
	rawTimestamp := peekTimestampBytes(line)
	if isCanonicalUTCISO(rawTimestamp) {
		if !hasCurrent || string(rawTimestamp) > current {
			return string(rawTimestamp), true
		}
		return current, false
	}
	if len(rawTimestamp) == 0 && bytes.IndexByte(line, '\\') < 0 {
		return current, false
	}
	normalizedTimestamp, normalizeError := reference.NormalizeISO(PeekTimestamp(line))
	if normalizeError != nil || (hasCurrent && normalizedTimestamp <= current) {
		return current, false
	}
	return normalizedTimestamp, true
}

// PeekEventName extracts the "event" value from a journal line without a full
// JSON decode. Returns "" when not found.
func PeekEventName(line []byte) string {
	return string(peekJSONStringBytes(line, eventKey))
}

// PeekTimestamp extracts the raw "timestamp" value from a journal line without
// a full JSON decode. Returns "" when not found.
func PeekTimestamp(line []byte) string {
	if rawTimestamp := peekTimestampBytes(line); rawTimestamp != nil {
		return string(rawTimestamp)
	}
	var envelope struct {
		Timestamp string `json:"timestamp"`
	}
	if bytes.IndexByte(line, '\\') >= 0 && json.Unmarshal(bytes.TrimPrefix(line, utf8BOM), &envelope) == nil {
		return envelope.Timestamp
	}
	return ""
}

func optInt(intValue *int64) string {
	if intValue == nil {
		return ""
	}
	return strconv.FormatInt(*intValue, 10)
}

func optFloat(floatValue *float64) string {
	if floatValue == nil {
		return ""
	}
	return strconv.FormatFloat(*floatValue, 'f', -1, 64)
}

var sha256HasherPool = sync.Pool{
	New: func() any {
		return sha256.New()
	},
}

// ComputeUID returns SHA256(timestamp + event + key identifiers) as hex. The
// key identifiers are chosen per event type so that the same in-game action is
// always mapped to the same UID, regardless of which file it was read from.
func ComputeUID(timestamp, event string, keys ...string) string {
	hasher := sha256HasherPool.Get().(hash.Hash)
	defer func() {
		hasher.Reset()
		sha256HasherPool.Put(hasher)
	}()

	_, _ = io.WriteString(hasher, timestamp)
	_, _ = io.WriteString(hasher, "\x00")
	_, _ = io.WriteString(hasher, event)
	for _, key := range keys {
		_, _ = io.WriteString(hasher, "\x00")
		_, _ = io.WriteString(hasher, key)
	}

	var digestBuffer [sha256.Size]byte
	sum := hasher.Sum(digestBuffer[:0])
	return hex.EncodeToString(sum)
}

func keyIdentifiers(eventType EventType, fields *commonFields, raw []byte) []string {
	body := strings.TrimSpace(string(fields.Body))
	switch eventType {
	case EventFSDJump, EventLocation, EventCarrierJump, EventFSSDiscoveryScan, EventFSDTarget:
		return []string{optInt(fields.SystemAddress)}
	case EventStartJump:
		return []string{strings.ToLower(strings.TrimSpace(fields.JumpType)), optInt(fields.SystemAddress)}
	case EventJetConeBoost:
		return []string{optFloat(fields.BoostValue)}
	case EventSynthesis:
		return []string{strings.ToLower(strings.TrimSpace(fields.Name))}
	case EventScan:
		return []string{optInt(fields.SystemAddress), optInt(fields.BodyID), fields.ScanType}
	case EventSAAScanComplete:
		return []string{optInt(fields.SystemAddress), optInt(fields.BodyID)}
	case EventScanOrganic:
		return []string{optInt(fields.SystemAddress), body, fields.Species, fields.ScanType}
	case EventCommander:
		return []string{fields.FID, fields.Commander}
	case EventClearSavedGame, EventNewCommander:
		commanderName := strings.TrimSpace(fields.Name)
		if commanderName == "" {
			commanderName = strings.TrimSpace(fields.Commander)
		}
		return []string{strings.TrimSpace(fields.FID), commanderName}
	case EventLoadGame:
		return []string{fields.FID, optInt(fields.ShipID)}
	case EventShipyardSwap:
		return []string{optInt(fields.ShipID), optInt(fields.StoreShipID)}
	case EventCarrierStats:
		return []string{optInt(fields.CarrierID), optFloat(fields.FuelLevel)}
	case EventCarrierDepositFuel:
		return []string{optInt(fields.CarrierID), optInt(fields.Total)}
	case EventCarrierJumpRequest:
		return []string{optInt(fields.CarrierID), optInt(fields.SystemAddress)}
	case EventDocked, EventUndocked:
		return []string{optInt(fields.SystemAddress), optInt(fields.MarketID)}
	case EventMultiSellExplorationData, EventSellExplorationData:
		return []string{optInt(fields.TotalEarnings)}
	case EventSellOrganicData:
		var totalValue, totalBonus int64
		for _, item := range fields.BioData {
			totalValue += item.Value
			totalBonus += item.Bonus
		}
		return []string{
			optInt(fields.MarketID),
			strconv.Itoa(len(fields.BioData)),
			strconv.FormatInt(totalValue, 10),
			strconv.FormatInt(totalBonus, 10),
		}
	case EventDied:
		return []string{fields.KillerName, fields.KillerShip}
	case EventResurrect:
		return []string{fields.Option, optInt(fields.Cost)}
	case EventNpcCrewPaidWage:
		return []string{optInt(fields.NpcCrewID), optInt(fields.Amount)}
	case EventStatistics, EventShutdown:
		return nil
	case EventMusic:
		return []string{strings.ToLower(strings.TrimSpace(fields.MusicTrack))}
	default:
		// Unknown shape: fall back to the whole canonical line.
		sum := sha256.Sum256(raw)
		return []string{hex.EncodeToString(sum[:])}
	}
}

func shouldPersistRelevantEvent(fields *commonFields) (EventType, bool) {
	eventType, knownEvent := ParseEventType(fields.Event)
	if !knownEvent || fields.Timestamp == "" {
		return 0, false
	}
	switch eventType {
	case EventStartJump:
		return eventType, strings.EqualFold(strings.TrimSpace(fields.JumpType), "Hyperspace")
	case EventSynthesis:
		return eventType, reference.FSDSynthesisBoostTier(fields.Name) > 0
	case EventMusic:
		return eventType, strings.EqualFold(strings.TrimSpace(fields.MusicTrack), "MainMenu")
	default:
		return eventType, true
	}
}

func populateParsedEventDetails(parsedEvent *Event, eventType EventType, fields *commonFields) {
	if (eventType == EventCommander || eventType == EventClearSavedGame || eventType == EventNewCommander) && parsedEvent.Commander == "" {
		parsedEvent.Commander = strings.TrimSpace(fields.Name)
	}
	switch {
	case fields.StarSystem != "":
		parsedEvent.SystemName = fields.StarSystem
	case fields.SystemName != "":
		parsedEvent.SystemName = fields.SystemName
	case eventType == EventFSDTarget:
		parsedEvent.SystemName = fields.Name
	}
	if eventType == EventScanOrganic && parsedEvent.BodyID == nil && len(fields.Body) > 0 {
		if parsedBodyID, numError := strconv.ParseInt(strings.TrimSpace(string(fields.Body)), 10, 64); numError == nil {
			parsedEvent.BodyID = &parsedBodyID
		}
	}
	if eventType == EventLocation && parsedEvent.BodyName == "" && len(fields.Body) > 0 {
		var bodyString string
		if json.Unmarshal(fields.Body, &bodyString) == nil {
			parsedEvent.BodyName = bodyString
		}
	}
	if coordX, coordY, coordZ, hasCoords := Vec(fields.StarPos); hasCoords {
		parsedEvent.StarPos = &reference.Vec3{X: coordX, Y: coordY, Z: coordZ}
	}
}

// ParseLine parses a journal line. ok is false when the line is not a relevant
// event (or is not valid JSON).
func ParseLine(line []byte, sourceFile string) (parsedEvent Event, ok bool, parseError error) {
	line = bytes.TrimSpace(bytes.TrimPrefix(line, utf8BOM))
	if len(line) == 0 || line[0] != '{' {
		return Event{}, false, nil
	}
	peekedEvent := peekJSONStringBytes(line, eventKey)
	if _, knownEvent := eventTypeByName[string(peekedEvent)]; !knownEvent {
		return Event{}, false, nil
	}
	var fields commonFields
	if unmarshalError := json.Unmarshal(line, &fields); unmarshalError != nil {
		return Event{}, false, fmt.Errorf("decode %s: %w", peekedEvent, unmarshalError)
	}
	eventType, persistEvent := shouldPersistRelevantEvent(&fields)
	if !persistEvent {
		return Event{}, false, nil
	}
	normalizedTimestamp, normalizeError := reference.NormalizeISO(fields.Timestamp)
	if normalizeError != nil {
		return Event{}, false, normalizeError
	}
	eventName := EventName(eventType)
	parsedEvent = Event{
		Timestamp:     normalizedTimestamp,
		Type:          eventType,
		Event:         eventName,
		Commander:     strings.TrimSpace(fields.Commander),
		FID:           strings.TrimSpace(fields.FID),
		SystemAddress: fields.SystemAddress,
		BodyID:        fields.BodyID,
		BodyName:      fields.BodyName,
		SourceFile:    sourceFile,
		Raw:           string(line),
	}
	populateParsedEventDetails(&parsedEvent, eventType, &fields)
	parsedEvent.UID = ComputeUID(normalizedTimestamp, eventName, keyIdentifiers(eventType, &fields, line)...)
	return parsedEvent, true, nil
}
