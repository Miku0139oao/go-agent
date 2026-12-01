package cron

// Importing time/tzdata embeds the IANA time zone database into the binary so
// per-job timezones (e.g. "Asia/Taipei") resolve even on systems without a
// zoneinfo installation, such as bare Windows machines, keeping the
// single-static-binary guarantee.
import _ "time/tzdata"
