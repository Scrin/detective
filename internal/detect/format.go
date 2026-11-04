package detect

import (
	"fmt"
	"math"
	"time"
)

// formatValue writes x in its unit for summaries.
func formatValue(unit string, x float64) string {
	switch unit {
	case "ratio":
		return fmt.Sprintf("%.1f%%", x*100)
	case "bytes":
		return formatBytes(x)
	case "seconds":
		if math.Abs(x) < 1 {
			return fmt.Sprintf("%.0f ms", x*1000)
		}
		return fmt.Sprintf("%.2f s", x)
	case "cores":
		return fmt.Sprintf("%.2f cores", x)
	case "per_second":
		return fmt.Sprintf("%.3g/s", x)
	case "count":
		return fmt.Sprintf("%.0f", x)
	}
	return fmt.Sprintf("%.3g", x)
}

func formatBytes(x float64) string {
	const unit = 1024
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	i := 0
	for math.Abs(x) >= unit && i < len(units)-1 {
		x /= unit
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%.0f B", x)
	}
	return fmt.Sprintf("%.1f %s", x, units[i])
}

// formatRate writes a change per hour in the value's unit.
func formatRate(unit string, perHour float64) string {
	if unit == "ratio" {
		return fmt.Sprintf("%.2f percentage points an hour", perHour*100)
	}
	return formatValue(unit, perHour) + " an hour"
}

// formatDuration writes d roughly, such as 14h or 3d 4h.
func formatDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "under a minute"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Round(time.Hour).Hours()))
	}
	days := int(d.Hours()) / 24
	return fmt.Sprintf("%dd %dh", days, int(d.Hours())%24)
}
