package hub

import (
	"encoding/json"
	"math"
	"time"
)

// sample is what the overview reads of the samples a Kula sends, and of those
// its history returns. Everything else in them is for the dashboard, which
// gets them whole.
type sample struct {
	Time time.Time `json:"ts"`
	CPU  struct {
		Total struct {
			Usage float64 `json:"usage"`
		} `json:"total"`
		Cores int     `json:"num_cores"`
		Temp  float64 `json:"temp"`
	} `json:"cpu"`
	Load struct {
		Load1 float64 `json:"load1"`
	} `json:"lavg"`
	Memory struct {
		Total   uint64  `json:"total"`
		Used    uint64  `json:"used"`
		UsedPct float64 `json:"used_pct"`
	} `json:"mem"`
	Swap struct {
		Total   uint64  `json:"total"`
		UsedPct float64 `json:"used_pct"`
	} `json:"swap"`
	Network struct {
		Interfaces []struct {
			Name   string  `json:"name"`
			RxMbps float64 `json:"rx_mbps"`
			TxMbps float64 `json:"tx_mbps"`
		} `json:"ifaces"`
	} `json:"net"`
	Disks struct {
		FileSystems []struct {
			Mount   string  `json:"mount"`
			UsedPct float64 `json:"used_pct"`
		} `json:"filesystems"`
	} `json:"disk"`
	System struct {
		Uptime float64 `json:"uptime_sec"`
	} `json:"sys"`
}

// Summary is an instance's latest sample as a card of the overview shows it.
type Summary struct {
	Time     time.Time `json:"ts"`
	CPU      float64   `json:"cpu"` // percent, as are Memory, Swap and Disk
	Cores    int       `json:"cores"`
	Temp     float64   `json:"temp,omitempty"`
	Load     float64   `json:"load"`
	Memory   float64   `json:"mem"`
	MemUsed  uint64    `json:"mem_used"`
	MemTotal uint64    `json:"mem_total"`
	Swap     float64   `json:"swap"`
	HasSwap  bool      `json:"has_swap"`
	// Disk is the usage of the fullest file system, mounted at Mount, which is
	// empty without one.
	Disk   float64 `json:"disk"`
	Mount  string  `json:"mount,omitempty"`
	Rx     float64 `json:"rx"` // Mbps over every interface but lo, as the dashboard's gauges
	Tx     float64 `json:"tx"`
	Uptime float64 `json:"uptime"` // seconds
}

func (s *sample) summary() *Summary {
	out := &Summary{
		Time: s.Time, CPU: s.CPU.Total.Usage, Cores: s.CPU.Cores, Temp: s.CPU.Temp, Load: s.Load.Load1,
		Memory: s.Memory.UsedPct, MemUsed: s.Memory.Used, MemTotal: s.Memory.Total,
		Swap: s.Swap.UsedPct, HasSwap: s.Swap.Total > 0, Uptime: s.System.Uptime,
	}
	for _, iface := range s.Network.Interfaces {
		if iface.Name != "lo" {
			out.Rx += iface.RxMbps
			out.Tx += iface.TxMbps
		}
	}
	for _, fs := range s.Disks.FileSystems {
		if out.Mount == "" || fs.UsedPct > out.Disk {
			out.Disk, out.Mount = fs.UsedPct, fs.Mount
		}
	}
	return out
}

// trendMinutes is how far back a card's trend line goes.
const trendMinutes = 60

// trend averages a percentage per minute over the last hour.
type trend [trendMinutes]struct {
	minute int64 // since the epoch
	sum    float64
	weight float64
}

// add counts value for the minute at falls in.
func (t *trend) add(at time.Time, value, weight float64) {
	minute := at.Unix() / 60
	slot := &t[((minute%trendMinutes)+trendMinutes)%trendMinutes]
	if slot.minute > minute || weight <= 0 {
		return // older than the hour the slot has moved on to
	}
	if slot.minute < minute {
		slot.minute, slot.sum, slot.weight = minute, 0, 0
	}
	slot.sum += value * weight
	slot.weight += weight
}

// noReading stands for a minute without a sample.
const noReading = -1

// values returns the averages, in whole percent, of the hour that ends with
// the minute of now, oldest first.
func (t *trend) values(now time.Time) []int {
	last := now.Unix() / 60
	out := make([]int, trendMinutes)
	for i := range out {
		minute := last - int64(trendMinutes-1-i)
		slot := t[((minute%trendMinutes)+trendMinutes)%trendMinutes]
		out[i] = noReading
		if slot.minute == minute && slot.weight > 0 {
			out[i] = int(math.Round(min(max(slot.sum/slot.weight, 0), 100)))
		}
	}
	return out
}

// historyAnswer is what the overview reads of GET /api/history.
type historyAnswer struct {
	Samples []struct {
		Time   time.Time     `json:"ts"`
		Covers time.Duration `json:"dur"`
		Data   *sample       `json:"data"`
	} `json:"samples"`
}

// addHistory fills the trend from the answer of an instance to a request for
// its last hour in minutes.
func addHistory(cpu *trend, body []byte) error {
	var answer historyAnswer
	if err := json.Unmarshal(body, &answer); err != nil {
		return err
	}
	for _, point := range answer.Samples {
		if point.Data == nil {
			continue
		}
		// A point stands for the time up to its stamp, which can be several
		// minutes: it counts for each by the seconds it covers.
		covers := min(max(point.Covers, time.Second), trendMinutes*time.Minute)
		for from, end := point.Time.Add(-covers), point.Time; from.Before(end); {
			next := from.Truncate(time.Minute).Add(time.Minute)
			if next.After(end) {
				next = end
			}
			cpu.add(from, point.Data.CPU.Total.Usage, next.Sub(from).Seconds())
			from = next
		}
	}
	return nil
}
