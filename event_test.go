package gonotify

import (
	"reflect"
	"sort"
	"strings"
	"testing"
)

// TestInotifyEvent_Is tests the Is function of InotifyEvent
func TestInotifyEvent_Is(t *testing.T) {
	var i InotifyEvent
	i.Mask = IN_ACCESS
	if !i.Is(IN_ACCESS) {
		t.Fail()
	}
}

// TestInotifyEvent_IsAny tests the IsAny function of InotifyEvent
func TestInotifyEvent_IsAny(t *testing.T) {
	var i InotifyEvent
	i.Mask = IN_ACCESS
	if !i.IsAny(IN_ACCESS, IN_ATTRIB) {
		t.Fail()
	}
}

// TestInotifyEvent_IsAll tests the IsAll function of InotifyEvent
func TestInotifyEvent_IsAll(t *testing.T) {
	var i InotifyEvent
	i.Mask = IN_ACCESS | IN_ATTRIB
	if !i.IsAll(IN_ACCESS, IN_ATTRIB) {
		t.Fail()
	}
}

// TestInotifyEvent_String tests the String function of InotifyEvent
func TestInotifyEvent_String(t *testing.T) {
	var i InotifyEvent
	i.Mask = IN_ACCESS | IN_ATTRIB | IN_CLOSE_WRITE
	if !strings.Contains(i.String(), "IN_ACCESS") {
		t.Fail()
	}
	if !strings.Contains(i.String(), "IN_ATTRIB") {
		t.Fail()
	}
	if !strings.Contains(i.String(), "IN_CLOSE_WRITE") {
		t.Fail()
	}
}

// The cases that TestInotifyEvent_Is, TestInotifyEvent_IsAny and TestInotifyEvent_IsAll do
// not have.
func TestInotifyEvent_Masks(t *testing.T) {
	event := InotifyEvent{Mask: IN_CREATE | IN_ISDIR}

	tests := []struct {
		name     string
		got      bool
		expected bool
	}{
		{"Is with one bit that is not set", event.Is(IN_DELETE), false},
		{"Is with all bits set", event.Is(IN_CREATE | IN_ISDIR), true},
		{"Is with one of two bits set", event.Is(IN_CREATE | IN_DELETE), false},
		{"IsAny with no mask that is set", event.IsAny(IN_DELETE, IN_MODIFY), false},
		{"IsAny with a mask of two bits, one set", event.IsAny(IN_CREATE | IN_DELETE), false},
		{"IsAny without masks", event.IsAny(), false},
		{"IsAll with one mask that is not set", event.IsAll(IN_CREATE, IN_DELETE), false},
		{"IsAll without masks", event.IsAll(), true},
	}

	for _, test := range tests {
		if test.got != test.expected {
			t.Errorf("%s: expected %v, but got %v", test.name, test.expected, test.got)
		}
	}
}

func TestInMaskToString(t *testing.T) {
	names := []struct {
		mask uint32
		name string
	}{
		{IN_ACCESS, "IN_ACCESS"},
		{IN_ATTRIB, "IN_ATTRIB"},
		{IN_CLOSE_WRITE, "IN_CLOSE_WRITE"},
		{IN_CLOSE_NOWRITE, "IN_CLOSE_NOWRITE"},
		{IN_CREATE, "IN_CREATE"},
		{IN_DELETE, "IN_DELETE"},
		{IN_DELETE_SELF, "IN_DELETE_SELF"},
		{IN_MODIFY, "IN_MODIFY"},
		{IN_MOVE_SELF, "IN_MOVE_SELF"},
		{IN_MOVED_FROM, "IN_MOVED_FROM"},
		{IN_MOVED_TO, "IN_MOVED_TO"},
		{IN_OPEN, "IN_OPEN"},
		{IN_IGNORED, "IN_IGNORED"},
		{IN_ISDIR, "IN_ISDIR"},
		{IN_Q_OVERFLOW, "IN_Q_OVERFLOW"},
		{IN_UNMOUNT, "IN_UNMOUNT"},
		// a bit that is not an event has no name
		{IN_ONESHOT, ""},
		{0, ""},
	}

	for _, test := range names {
		if got := InMaskToString(test.mask); got != test.name {
			t.Errorf("Expected %q for the mask %#x, but got %q", test.name, test.mask, got)
		}
	}

	// InMaskToString does not write the names of a mask with more than one bit in a fixed
	// order, so the names are sorted before the comparison
	combined := []struct {
		mask     uint32
		expected []string
	}{
		{IN_CREATE | IN_ISDIR, []string{"IN_CREATE", "IN_ISDIR"}},
		{IN_MOVE, []string{"IN_MOVED_FROM", "IN_MOVED_TO"}},
		{IN_CLOSE | IN_ONESHOT, []string{"IN_CLOSE_NOWRITE", "IN_CLOSE_WRITE"}},
	}

	for _, test := range combined {
		names := strings.Split(InMaskToString(test.mask), "|")
		sort.Strings(names)

		if !reflect.DeepEqual(names, test.expected) {
			t.Errorf("Expected %v for the mask %#x, but got %v", test.expected, test.mask, names)
		}
	}
}

func TestEventStrings(t *testing.T) {
	event := InotifyEvent{Wd: 3, EntryName: "f", Path: "/dir/f", Mask: IN_CREATE, Cookie: 7}

	tests := []struct {
		name     string
		got      string
		expected string
	}{
		{"InotifyEvent.String", event.String(),
			"{Wd=3, EntryName=f, Path=/dir/f, Cookie=7, Mask=IN_CREATE}"},
		{"InotifyEvent.GoString", event.GoString(),
			"gonotify.InotifyEvent{Wd=3, EntryName=f, Path=/dir/f, Cookie=0x7, Mask=0x100=IN_CREATE}"},
		{"FileEvent.String", FileEvent{InotifyEvent: event}.String(),
			"{InotifyEvent={Wd=3, EntryName=f, Path=/dir/f, Cookie=7, Mask=IN_CREATE}, Eof=false}"},
		{"FileEvent.GoString", FileEvent{Eof: true}.GoString(),
			"gonotify.FileEvent{InotifyEvent=gonotify.InotifyEvent{Wd=0, EntryName=, Path=, Cookie=0x0, Mask=0x0=}, Eof=true}"},
	}

	for _, test := range tests {
		if test.got != test.expected {
			t.Errorf("%s: expected %s, but got %s", test.name, test.expected, test.got)
		}
	}
}

// In v3 the field Name held the full path. v4 has no field Name, so that code written for v3
// does not compile and cannot read a different value without notice.
func TestEventHasNoFieldName(t *testing.T) {
	for _, event := range []interface{}{InotifyEvent{}, FileEvent{}} {
		eventType := reflect.TypeOf(event)

		if _, found := eventType.FieldByName("Name"); found {
			t.Errorf("%s has the field Name", eventType)
		}
	}
}
