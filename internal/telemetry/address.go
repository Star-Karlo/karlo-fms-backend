package telemetry

// ComposeAddress joins the place parts that exist, most specific first. Kota
// and kabupaten are alternatives (city vs regency), so only the one present
// is used; the result is never empty when any part is known.
func ComposeAddress(jalan, kecamatan, kota, kabupaten, provinsi string) string {
	city := kota
	if city == "" {
		city = kabupaten
	}
	out := ""
	for _, part := range []string{jalan, kecamatan, city, provinsi} {
		if part == "" {
			continue
		}
		if out != "" {
			out += ", "
		}
		out += part
	}
	return out
}

// Address names the place of the position, nil when nothing is known.
func (p Position) Address() *string {
	a := ComposeAddress(p.Jalan, p.Kecamatan, p.Kota, p.Kabupaten, p.Provinsi)
	if a == "" {
		return nil
	}
	return &a
}
