package codec

import (
	"bytes"
	"testing"

	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type sampleData struct {
	Name  string `json:"name" yaml:"name"`
	Value int    `json:"value" yaml:"value"`
}

func TestJSONRoundTrip(t *testing.T) {
	c := &JSON{}
	want := sampleData{Name: "json", Value: 42}

	data, err := c.Marshal(want)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}

	var got sampleData
	if err := c.Unmarshal(data, &got); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if got != want {
		t.Fatalf("Unmarshal() = %#v, want %#v", got, want)
	}
}

func TestJSONUnmarshalInvalidInput(t *testing.T) {
	if err := (&JSON{}).Unmarshal([]byte(`{"name":`), &sampleData{}); err == nil {
		t.Fatal("Unmarshal() error = nil, want error")
	}
}

func TestJSONUnmarshalNullPointer(t *testing.T) {
	var got *sampleData
	if err := (&JSON{}).Unmarshal([]byte("null"), &got); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if got != nil {
		t.Fatalf("Unmarshal() = %#v, want nil", got)
	}
}

func TestYAMLRoundTrip(t *testing.T) {
	c := &YAML{}
	want := sampleData{Name: "yaml", Value: 84}

	data, err := c.Marshal(want)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}

	var got sampleData
	if err := c.Unmarshal(data, &got); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if got != want {
		t.Fatalf("Unmarshal() = %#v, want %#v", got, want)
	}
}

func TestYAMLUnmarshalInvalidInput(t *testing.T) {
	if err := (&YAML{}).Unmarshal([]byte("name: ["), &sampleData{}); err == nil {
		t.Fatal("Unmarshal() error = nil, want error")
	}
}

func TestYAMLUnmarshalNullPointer(t *testing.T) {
	var got *sampleData
	if err := (&YAML{}).Unmarshal([]byte("null\n"), &got); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if got != nil {
		t.Fatalf("Unmarshal() = %#v, want nil", got)
	}
}

func TestProtobufRoundTrip(t *testing.T) {
	c := &Protobuf{}
	want := wrapperspb.String("protobuf")

	data, err := c.Marshal(want)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}

	got := &wrapperspb.StringValue{}
	if err := c.Unmarshal(data, got); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if got.Value != want.Value {
		t.Fatalf("Unmarshal() = %q, want %q", got.Value, want.Value)
	}
}

func TestProtobufRejectsNonMessages(t *testing.T) {
	c := &Protobuf{}
	if _, err := c.Marshal(sampleData{}); err == nil {
		t.Fatal("Marshal() error = nil, want error")
	}
	if err := c.Unmarshal(nil, &sampleData{}); err == nil {
		t.Fatal("Unmarshal() error = nil, want error")
	}
	var notMessage *sampleData
	if err := c.Unmarshal(nil, &notMessage); err == nil {
		t.Fatal("Unmarshal() into a pointer to a non-message error = nil, want error")
	}
}

// Stores decode with Unmarshal(data, &v). When T is *wrapperspb.StringValue,
// that argument is a pointer to a nil message pointer.
func TestProtobufUnmarshalPointerToMessagePointer(t *testing.T) {
	c := &Protobuf{}
	want := wrapperspb.String("protobuf")
	data, err := c.Marshal(want)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}

	var got *wrapperspb.StringValue
	if err := c.Unmarshal(data, &got); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if got == nil || got.GetValue() != want.GetValue() {
		t.Fatalf("Unmarshal() = %#v, want %q", got, want.GetValue())
	}
}

// Protobuf randomizes map order unless told otherwise. The SQL stores compare
// encodings, so equal messages have to encode to equal bytes.
func TestProtobufMarshalIsDeterministic(t *testing.T) {
	c := &Protobuf{}
	msg := func() *structpb.Struct {
		s, err := structpb.NewStruct(map[string]any{"a": 1, "b": 2, "c": 3, "d": 4, "e": 5})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	want, err := c.Marshal(msg())
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	for i := range 100 {
		got, err := c.Marshal(msg())
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("Marshal() call %d = %x, want %x", i, got, want)
		}
	}
}

// Values that hold no message are refused, not dereferenced.
func TestProtobufRejectsNil(t *testing.T) {
	c := &Protobuf{}
	var nilMsg *wrapperspb.StringValue
	for _, v := range []any{nil, nilMsg, "text"} {
		if _, err := c.Marshal(v); err == nil {
			t.Errorf("Marshal(%#v) succeeded", v)
		}
	}
	var nilPtr **wrapperspb.StringValue
	for _, v := range []any{nil, "text", nilMsg, nilPtr} {
		if err := c.Unmarshal(nil, v); err == nil {
			t.Errorf("Unmarshal into %#v succeeded", v)
		}
	}
	text := "text"
	ptr := &text
	if err := c.Unmarshal(nil, &ptr); err == nil {
		t.Error("Unmarshal into a pointer to another type succeeded")
	}
}

func TestProtoEqual(t *testing.T) {
	a, b := wrapperspb.String("x"), wrapperspb.String("x")
	if _, err := (&Protobuf{}).Marshal(a); err != nil { // changes a's internal state
		t.Fatal(err)
	}
	if !ProtoEqual(a, b) {
		t.Error("equal messages reported as different")
	}
	if ProtoEqual(a, wrapperspb.String("y")) {
		t.Error("different messages reported as equal")
	}
	if ProtoEqual(a, nil) || !ProtoEqual[*wrapperspb.StringValue](nil, nil) {
		t.Error("nil is equal to nil only")
	}
}
