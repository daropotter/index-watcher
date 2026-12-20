package output

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/daropotter/index-watcher/internal/query"
)

// formatTime renders unix nanoseconds per the date format.
func (f *formatter) formatTime(ns int64) string {
	t := time.Unix(0, ns).In(f.loc)
	switch f.dateFmt {
	case "iso":
		return t.Format("2006-01-02 15:04:05")
	case "rfc3339":
		return t.Format(time.RFC3339)
	case "rfc3339nano":
		return t.Format(time.RFC3339Nano)
	case "unix":
		return strconv.FormatInt(floorDiv(ns, int64(time.Second)), 10)
	case "unixms":
		return strconv.FormatInt(floorDiv(ns, int64(time.Millisecond)), 10)
	case "unixns":
		return strconv.FormatInt(ns, 10)
	case "relative":
		return Relative(t, f.now)
	case "date":
		return t.Format("2006-01-02")
	}
	if strings.Contains(f.dateFmt, "%") {
		return Strftime(t, f.dateFmt)
	}
	return t.Format(f.dateFmt)
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// Relative renders t relative to now: "just now", "3h ago", "in 2d".
func Relative(t, now time.Time) string {
	d := now.Sub(t)
	future := d < 0
	if future {
		d = -d
	}
	var s string
	switch {
	case d < time.Second:
		return "just now"
	case d < time.Minute:
		s = fmt.Sprintf("%ds", int(d/time.Second))
	case d < time.Hour:
		s = fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 24*time.Hour:
		s = fmt.Sprintf("%dh", int(d/time.Hour))
	case d < 365*24*time.Hour:
		s = fmt.Sprintf("%dd", int(d/(24*time.Hour)))
	default:
		s = fmt.Sprintf("%dy", int(d/(365*24*time.Hour)))
	}
	if future {
		return "in " + s
	}
	return s + " ago"
}

// formatSize renders a byte count per the size format.
func (f *formatter) formatSize(n int64) string {
	switch f.sizeFmt {
	case "bytes":
		return strconv.FormatInt(n, 10)
	case "si":
		return FormatSize(n, 1000, []string{"kB", "MB", "GB", "TB", "PB", "EB"})
	}
	return FormatSize(n, 1024, []string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"})
}

// FormatSize renders n bytes with the given unit base: "512 B", "1.2 MiB",
// "340 KiB". Values below 10 units get one decimal.
func FormatSize(n int64, base float64, units []string) string {
	neg := n < 0
	v := math.Abs(float64(n))
	if v < base {
		return strconv.FormatInt(n, 10) + " B"
	}
	unit := -1
	for v >= base && unit < len(units)-1 {
		v /= base
		unit++
	}
	var s string
	if v < 9.95 {
		s = strconv.FormatFloat(v, 'f', 1, 64)
	} else {
		r := math.Round(v)
		if r >= base && unit < len(units)-1 {
			unit++
			s = strconv.FormatFloat(r/base, 'f', 1, 64)
		} else {
			s = strconv.FormatFloat(r, 'f', 0, 64)
		}
	}
	if neg {
		s = "-" + s
	}
	return s + " " + units[unit]
}

// formatMode renders a full st_mode per the mode format.
func (f *formatter) formatMode(m int64) string {
	if f.modeFmt == "octal" {
		return fmt.Sprintf("%04o", m&0o7777)
	}
	return query.FormatPerms(uint32(m))
}

var (
	shortDays   = []string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"}
	shortMonths = []string{"Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"}
)

// Strftime formats t with C strftime directives: %Y %y %C %m %d %e %j %H %I
// %k %l %M %S %N (nanoseconds) %L (milliseconds) %p %P %a %A %b %h %B %u %w
// %Z %z %s %F %T %D %R %r %c %x %X %n %t %%. Unknown directives are kept
// verbatim.
func Strftime(t time.Time, layout string) string {
	var b strings.Builder
	for i := 0; i < len(layout); i++ {
		c := layout[i]
		if c != '%' || i+1 >= len(layout) {
			b.WriteByte(c)
			continue
		}
		i++
		d := layout[i]
		switch d {
		case 'Y':
			fmt.Fprintf(&b, "%04d", t.Year())
		case 'y':
			fmt.Fprintf(&b, "%02d", t.Year()%100)
		case 'C':
			fmt.Fprintf(&b, "%02d", t.Year()/100)
		case 'm':
			fmt.Fprintf(&b, "%02d", int(t.Month()))
		case 'd':
			fmt.Fprintf(&b, "%02d", t.Day())
		case 'e':
			fmt.Fprintf(&b, "%2d", t.Day())
		case 'j':
			fmt.Fprintf(&b, "%03d", t.YearDay())
		case 'H':
			fmt.Fprintf(&b, "%02d", t.Hour())
		case 'k':
			fmt.Fprintf(&b, "%2d", t.Hour())
		case 'I':
			fmt.Fprintf(&b, "%02d", hour12(t))
		case 'l':
			fmt.Fprintf(&b, "%2d", hour12(t))
		case 'M':
			fmt.Fprintf(&b, "%02d", t.Minute())
		case 'S':
			fmt.Fprintf(&b, "%02d", t.Second())
		case 'N':
			fmt.Fprintf(&b, "%09d", t.Nanosecond())
		case 'L':
			fmt.Fprintf(&b, "%03d", t.Nanosecond()/1e6)
		case 'p':
			b.WriteString(ampm(t))
		case 'P':
			b.WriteString(strings.ToLower(ampm(t)))
		case 'a':
			b.WriteString(shortDays[t.Weekday()])
		case 'A':
			b.WriteString(t.Weekday().String())
		case 'b', 'h':
			b.WriteString(shortMonths[t.Month()-1])
		case 'B':
			b.WriteString(t.Month().String())
		case 'u':
			wd := int(t.Weekday())
			if wd == 0 {
				wd = 7
			}
			b.WriteString(strconv.Itoa(wd))
		case 'w':
			b.WriteString(strconv.Itoa(int(t.Weekday())))
		case 'Z':
			name, _ := t.Zone()
			b.WriteString(name)
		case 'z':
			b.WriteString(t.Format("-0700"))
		case 's':
			b.WriteString(strconv.FormatInt(t.Unix(), 10))
		case 'F':
			b.WriteString(t.Format("2006-01-02"))
		case 'T':
			b.WriteString(t.Format("15:04:05"))
		case 'D', 'x':
			b.WriteString(t.Format("01/02/06"))
		case 'R':
			b.WriteString(t.Format("15:04"))
		case 'r':
			b.WriteString(t.Format("03:04:05 PM"))
		case 'X':
			b.WriteString(t.Format("15:04:05"))
		case 'c':
			b.WriteString(t.Format("Mon Jan _2 15:04:05 2006"))
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case '%':
			b.WriteByte('%')
		default:
			b.WriteByte('%')
			b.WriteByte(d)
		}
	}
	return b.String()
}

func hour12(t time.Time) int {
	h := t.Hour() % 12
	if h == 0 {
		h = 12
	}
	return h
}

func ampm(t time.Time) string {
	if t.Hour() < 12 {
		return "AM"
	}
	return "PM"
}
