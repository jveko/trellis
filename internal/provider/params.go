package provider

import (
	"strings"
	"time"
)

var isoCountryNames = map[string]string{
	"AE": "united arab emirates",
	"AR": "argentina",
	"AT": "austria",
	"AU": "australia",
	"BD": "bangladesh",
	"BE": "belgium",
	"BG": "bulgaria",
	"BR": "brazil",
	"CA": "canada",
	"CH": "switzerland",
	"CL": "chile",
	"CN": "china",
	"CO": "colombia",
	"CZ": "czechia",
	"DE": "germany",
	"DK": "denmark",
	"EC": "ecuador",
	"EG": "egypt",
	"ES": "spain",
	"FI": "finland",
	"FR": "france",
	"GB": "united kingdom",
	"GR": "greece",
	"HK": "hong kong",
	"HU": "hungary",
	"ID": "indonesia",
	"IE": "ireland",
	"IL": "israel",
	"IN": "india",
	"IS": "iceland",
	"IT": "italy",
	"JP": "japan",
	"KE": "kenya",
	"KR": "south korea",
	"MX": "mexico",
	"MY": "malaysia",
	"NG": "nigeria",
	"NL": "netherlands",
	"NO": "norway",
	"NZ": "new zealand",
	"PE": "peru",
	"PH": "philippines",
	"PK": "pakistan",
	"PL": "poland",
	"PT": "portugal",
	"RO": "romania",
	"RU": "russia",
	"SA": "saudi arabia",
	"SE": "sweden",
	"SG": "singapore",
	"SK": "slovakia",
	"TH": "thailand",
	"TR": "turkey",
	"TW": "taiwan",
	"UA": "ukraine",
	"US": "united states",
	"UY": "uruguay",
	"VE": "venezuela",
	"VN": "vietnam",
	"ZA": "south africa",
}

var countryCodesByName = func() map[string]string {
	out := make(map[string]string, len(isoCountryNames))
	for code, name := range isoCountryNames {
		out[name] = code
	}
	return out
}()

// CountryCode returns the uppercase ISO 3166-1 alpha-2 code for a country
// code or common country name, or "" when unknown.
func CountryCode(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if len(s) == 2 {
		code := strings.ToUpper(s)
		if code == "UK" {
			code = "GB"
		}
		if _, ok := isoCountryNames[code]; ok {
			return code
		}
		return ""
	}
	return countryCodesByName[strings.ToLower(s)]
}

// CountryName returns the lowercase full country name accepted by providers
// such as Tavily, or "" when unknown.
func CountryName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if code := CountryCode(s); code != "" {
		return isoCountryNames[code]
	}
	if len(s) > 2 {
		return strings.ToLower(s)
	}
	return ""
}

// ValidDate returns raw when it is a valid YYYY-MM-DD date, else "".
func ValidDate(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return ""
	}
	return t.Format("2006-01-02")
}
