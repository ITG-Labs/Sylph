package telemetry

func SafeRecord(r Record) (Record, bool) {
	if !uuid.MatchString(r.RequestID) {
		r.RequestID = ""
	}
	fields := r.Fields
	r.Fields = nil
	if r.Message == "http_request" || r.Message == "http_panic" {
		for key, check := range httpFields {
			if value, ok := fields[key]; ok && check(value) {
				if r.Fields == nil {
					r.Fields = make(map[string]string)
				}
				r.Fields[key] = value
			}
		}
	}
	if r.At.IsZero() || !validRecord(r) {
		return Record{}, false
	}
	r.At = r.At.UTC()
	return r, true
}
