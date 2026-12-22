package storage

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"kula/internal/collector"
)

// TestCodecPersistsEveryField guards against a field that is collected,
// aggregated and charted but never written to the positional codec: it shows on
// the live tail and reads 0 or empty in every stored record.
// TestAggregationPoliciesCoverSampleSchema only proves that each number has a
// policy; this proves that every field survives encode → decode in every block,
// in lists of two.
//
// Every field gets a value of its own, so a decoder that swaps two fields fails
// as well as one that drops a field. Numbers stay in 2..91 so they survive the
// narrowest encodings (uint8, clamped percentages) and are exact in float32.
func TestCodecPersistsEveryField(t *testing.T) {
	at := time.Date(2026, 11, 7, 10, 0, 0, 123456789, time.UTC)
	record := &AggregatedSample{
		Timestamp: at, Duration: time.Minute, AggregationVersion: currentAggregationVersion,
		Data: &collector.Sample{}, Min: &collector.Sample{}, Max: &collector.Sample{},
	}
	n := 0
	for _, sample := range []*collector.Sample{record.Data, record.Min, record.Max} {
		walkFields(reflect.ValueOf(sample), "", func(path string, field reflect.Value) {
			n++
			switch {
			case field.Kind() == reflect.String:
				field.SetString(fmt.Sprintf("text %d", n))
			case field.Kind() == reflect.Bool:
				field.SetBool(true)
			default:
				field.Set(reflect.ValueOf(n%90 + 2).Convert(field.Type()))
			}
		})
		sample.System.UptimeHuman = collector.FormatUptime(sample.System.Uptime) // not stored: made from the uptime
	}
	record.Min.System.UserCount, record.Min.Apps.Mysql.ReplicaSecondsBehind = -1, -1 // unknown

	encoded, err := encodeSample(record)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	decoded, err := decodeSample(encoded)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !decoded.Timestamp.Equal(at) || decoded.Duration != time.Minute || decoded.AggregationVersion != currentAggregationVersion {
		t.Errorf("read a record of %v, %v, version %d", decoded.Timestamp, decoded.Duration, decoded.AggregationVersion)
	}
	for name, block := range map[string][2]*collector.Sample{
		"data": {record.Data, decoded.Data}, "min": {record.Min, decoded.Min}, "max": {record.Max, decoded.Max},
	} {
		read := map[string]string{}
		walkFields(reflect.ValueOf(&block[1]), "", func(path string, field reflect.Value) { read[path] = fmt.Sprint(field) })
		walkFields(reflect.ValueOf(&block[0]), "", func(path string, field reflect.Value) {
			if wrote := fmt.Sprint(field); wrote != read[path] {
				t.Errorf("%s%s: wrote %s, read %s", name, path, wrote, read[path])
			}
		})
	}
}

// walkFields visits every exported field below v that holds a value, by its
// path. What is nil or empty on the way is made: a pointer's target, a list of
// two, a map with one entry. Times are left out.
func walkFields(v reflect.Value, path string, visit func(path string, field reflect.Value)) {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			v.Set(reflect.New(v.Type().Elem()))
		}
		walkFields(v.Elem(), path, visit)
	case reflect.Struct:
		for i := range v.NumField() {
			if field := v.Type().Field(i); v.Type() != timeValueType && field.IsExported() {
				walkFields(v.Field(i), path+"."+field.Name, visit)
			}
		}
	case reflect.Slice:
		if v.Len() == 0 {
			v.Set(reflect.MakeSlice(v.Type(), 2, 2))
		}
		for i := range v.Len() {
			walkFields(v.Index(i), fmt.Sprintf("%s[%d]", path, i), visit)
		}
	case reflect.Map:
		if v.Len() == 0 {
			v.Set(reflect.MakeMap(v.Type()))
			v.SetMapIndex(reflect.ValueOf("group"), reflect.Zero(v.Type().Elem()))
		}
		for _, key := range v.MapKeys() {
			entry := reflect.New(v.Type().Elem()).Elem()
			entry.Set(v.MapIndex(key))
			walkFields(entry, path+"["+key.String()+"]", visit)
			v.SetMapIndex(key, entry)
		}
	default:
		visit(path, v)
	}
}
