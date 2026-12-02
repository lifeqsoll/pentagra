package autodetect

import (
	"regexp"
	"sort"
	"strings"
	"time"

	"penta/internal/profiles"
	"penta/internal/report"
)

var serverSignals = []struct {
	pattern *regexp.Regexp
	name    string
}{
	{regexp.MustCompile(`(?i)\bnginx(?:/([a-z0-9._-]+))?`), "Nginx (self-reported)"},
	{regexp.MustCompile(`(?i)\bapache(?:/([a-z0-9._-]+))?`), "Apache HTTP Server (self-reported)"},
	{regexp.MustCompile(`(?i)\bopenresty(?:/([a-z0-9._-]+))?`), "OpenResty (self-reported)"},
	{regexp.MustCompile(`(?i)\bcaddy(?:/([a-z0-9._-]+))?`), "Caddy (self-reported)"},
	{regexp.MustCompile(`(?i)\bmicrosoft-iis(?:/([a-z0-9._-]+))?`), "Microsoft IIS (self-reported)"},
	{regexp.MustCompile(`(?i)\blighttpd(?:/([a-z0-9._-]+))?`), "lighttpd (self-reported)"},
}

func fingerprintHTTP(observation HTTPObservation, responseEvidenceID string, headerEvidenceIDs map[string]string) []Fingerprint {
	if observation.Status != ProbeStatusComplete || responseEvidenceID == "" {
		return nil
	}
	collectedAt := observation.CollectedAt
	if collectedAt.IsZero() {
		collectedAt = time.Now()
	}
	result := []Fingerprint{{
		Name: "HTTP endpoint", Target: observation.Target, Category: "web_endpoint",
		ConfidenceClass: report.ConfidenceVerified, ConfidenceRationale: report.ConfidenceRationale(report.ConfidenceVerified), VerificationStatus: report.VerificationVerified,
		EvidenceIDs: []string{responseEvidenceID}, Source: "HTTP HEAD response", Timestamp: collectedAt.UTC(),
		Method: "authorized HTTP HEAD", Limitations: []string{"Only status and allowlisted headers were observed; response bodies were not read."},
	}}
	server := observation.Headers["Server"]
	if id := headerEvidenceIDs["Server"]; server != "" && id != "" {
		for _, signal := range serverSignals {
			if signal.pattern.MatchString(server) {
				result = append(result, Fingerprint{
					Name: signal.name, Target: observation.Target, Category: "web_server",
					ConfidenceClass: report.ConfidenceSelfReported, ConfidenceRationale: report.ConfidenceRationale(report.ConfidenceSelfReported), VerificationStatus: report.VerificationUnverified,
					EvidenceIDs: []string{id}, Source: "HTTP Server header", Timestamp: collectedAt.UTC(),
					Method: "self-reported HTTP response header", Limitations: []string{"Server headers are self-reported and can be changed or spoofed."},
				})
				break
			}
		}
	}
	powered := observation.Headers["X-Powered-By"]
	if id := headerEvidenceIDs["X-Powered-By"]; powered != "" && id != "" {
		for _, signal := range []struct {
			pattern *regexp.Regexp
			name    string
		}{
			{regexp.MustCompile(`(?i)\bphp(?:/([0-9.]+))?`), "PHP (self-reported)"},
			{regexp.MustCompile(`(?i)\bexpress(?:/([0-9.]+))?`), "Express.js (self-reported)"},
			{regexp.MustCompile(`(?i)\basp\.net\b`), "ASP.NET (self-reported)"},
			{regexp.MustCompile(`(?i)\bdjango(?:/([0-9.]+))?`), "Django (self-reported)"},
		} {
			if signal.pattern.MatchString(powered) {
				result = append(result, Fingerprint{
					Name: signal.name, Target: observation.Target, Category: "application_technology",
					ConfidenceClass: report.ConfidenceSelfReported, ConfidenceRationale: report.ConfidenceRationale(report.ConfidenceSelfReported), VerificationStatus: report.VerificationUnverified,
					EvidenceIDs: []string{id}, Source: "HTTP X-Powered-By header", Timestamp: collectedAt.UTC(),
					Method: "self-reported HTTP response header", Limitations: []string{"The application header is self-reported and does not prove the backend implementation."},
				})
				break
			}
		}
	}
	if id := headerEvidenceIDs["Via"]; id != "" {
		result = append(result, Fingerprint{
			Name: "HTTP intermediary indicated", Target: observation.Target, Category: "reverse_proxy",
			ConfidenceClass: report.ConfidenceSelfReported, ConfidenceRationale: report.ConfidenceRationale(report.ConfidenceSelfReported), VerificationStatus: report.VerificationUnverified,
			EvidenceIDs: []string{id}, Source: "HTTP Via header", Timestamp: collectedAt.UTC(),
			Method: "self-reported HTTP response header", Limitations: []string{"The header indicates an intermediary but does not identify its operator or topology."},
		})
	}
	if id := headerEvidenceIDs["X-Cache"]; id != "" {
		result = append(result, Fingerprint{
			Name: "HTTP caching layer indicated", Target: observation.Target, Category: "cdn",
			ConfidenceClass: report.ConfidenceSelfReported, ConfidenceRationale: report.ConfidenceRationale(report.ConfidenceSelfReported), VerificationStatus: report.VerificationUnverified,
			EvidenceIDs: []string{id}, Source: "HTTP X-Cache header", Timestamp: collectedAt.UTC(),
			Method: "self-reported HTTP response header", Limitations: []string{"The header alone does not identify the caching provider."},
		})
	}
	if id := headerEvidenceIDs["CF-Ray"]; id != "" {
		result = append(result, Fingerprint{
			Name: "Cloudflare edge indicator", Target: observation.Target, Category: "cdn",
			ConfidenceClass: report.ConfidenceSelfReported, ConfidenceRationale: report.ConfidenceRationale(report.ConfidenceSelfReported), VerificationStatus: report.VerificationUnverified,
			EvidenceIDs: []string{id}, Source: "HTTP CF-Ray header", Timestamp: collectedAt.UTC(),
			Method: "observed response header", Limitations: []string{"This is an edge-service signal and does not establish the origin server or ownership."},
		})
	}
	return result
}

func fingerprintDNS(observation *DNSObservation, evidenceIDs map[string]string) []Fingerprint {
	if observation == nil {
		return nil
	}
	var result []Fingerprint
	cnameEvidence := evidenceIDs["CNAME"]
	if cnameEvidence == "" {
		return nil
	}
	var cname string
	for _, record := range observation.Records {
		if record.Type == "CNAME" && len(record.Values) > 0 {
			cname = strings.ToLower(strings.Join(record.Values, " "))
			break
		}
	}
	for _, provider := range []struct {
		fragment string
		name     string
	}{
		{"cloudflare", "Cloudflare-associated DNS alias"},
		{"cloudfront", "CloudFront-associated DNS alias"},
		{"fastly", "Fastly-associated DNS alias"},
		{"akamai", "Akamai-associated DNS alias"},
		{"bunny", "Bunny CDN-associated DNS alias"},
	} {
		if strings.Contains(cname, provider.fragment) {
			result = append(result, Fingerprint{
				Name: provider.name, Target: observation.Host, Category: "cdn",
				ConfidenceClass: report.ConfidenceInferred, ConfidenceRationale: report.ConfidenceRationale(report.ConfidenceInferred), VerificationStatus: report.VerificationUnverified,
				EvidenceIDs: []string{cnameEvidence}, Source: "DNS CNAME", Timestamp: observation.CollectedAt.UTC(),
				Method: "passive DNS alias observation", Limitations: []string{"A DNS alias indicates a provider-related route but does not prove traffic is served exclusively by that provider."},
			})
		}
	}
	return result
}

func fingerprintTLS(observation TLSObservation, evidenceID string) []Fingerprint {
	if observation.Status != ProbeStatusComplete || evidenceID == "" {
		return nil
	}
	result := []Fingerprint{{
		Name: "TLS endpoint", Target: observation.Target, Category: "tls_endpoint",
		ConfidenceClass: report.ConfidenceVerified, ConfidenceRationale: report.ConfidenceRationale(report.ConfidenceVerified), VerificationStatus: report.VerificationVerified,
		EvidenceIDs: []string{evidenceID}, Source: "TLS handshake", Timestamp: observation.CollectedAt.UTC(),
		Method: "authorized TLS handshake", Limitations: []string{"One handshake describes this endpoint and time; it does not establish TLS policy across other services."},
	}}
	if observation.Verified {
		result = append(result, Fingerprint{
			Name: "TLS certificate verified", Target: observation.Target, Category: "tls_certificate",
			ConfidenceClass: report.ConfidenceVerified, ConfidenceRationale: report.ConfidenceRationale(report.ConfidenceVerified), VerificationStatus: report.VerificationVerified,
			EvidenceIDs: []string{evidenceID}, Source: "standard X.509 verification", Timestamp: observation.CollectedAt.UTC(),
			Method: "standard certificate chain and host verification", Limitations: []string{"Verification applies to the observed certificate chain and current trust store."},
		})
	} else {
		result = append(result, Fingerprint{
			Name: "TLS certificate verification failed", Target: observation.Target, Category: "tls_certificate",
			ConfidenceClass: report.ConfidenceVerified, ConfidenceRationale: report.ConfidenceRationale(report.ConfidenceVerified), VerificationStatus: report.VerificationVerified,
			EvidenceIDs: []string{evidenceID}, Source: "standard X.509 verification", Timestamp: observation.CollectedAt.UTC(),
			Method: "standard certificate chain and host verification", Limitations: []string{"The handshake exposed certificate metadata, but no application request was sent after failed verification."},
		})
	}
	return result
}

func mergeFingerprints(fingerprints []Fingerprint) []Fingerprint {
	type merged struct {
		fingerprint Fingerprint
	}
	byKey := make(map[string]*merged)
	for _, fingerprint := range fingerprints {
		key := fingerprint.Target + "|" + fingerprint.Category + "|" + fingerprint.Name + "|" + fingerprint.Source
		entry, ok := byKey[key]
		if !ok {
			fingerprint.EvidenceIDs = uniqueSorted(fingerprint.EvidenceIDs)
			fingerprint.Limitations = uniqueSorted(fingerprint.Limitations)
			entry = &merged{fingerprint: fingerprint}
			byKey[key] = entry
		}
		entry.fingerprint.EvidenceIDs = uniqueSorted(append(entry.fingerprint.EvidenceIDs, fingerprint.EvidenceIDs...))
		entry.fingerprint.Limitations = uniqueSorted(append(entry.fingerprint.Limitations, fingerprint.Limitations...))
		if fingerprint.Timestamp.After(entry.fingerprint.Timestamp) {
			entry.fingerprint.Timestamp = fingerprint.Timestamp
		}
	}
	result := make([]Fingerprint, 0, len(byKey))
	for _, entry := range byKey {
		result = append(result, entry.fingerprint)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Target != result[j].Target {
			return result[i].Target < result[j].Target
		}
		if result[i].Category != result[j].Category {
			return result[i].Category < result[j].Category
		}
		return result[i].Name < result[j].Name
	})
	return result
}

func recommendProfiles(registry *profiles.Registry, fingerprints []Fingerprint) []ProfileRecommendation {
	if registry == nil {
		return nil
	}
	type observedEvidence struct {
		ids   []string
		class report.ConfidenceClass
	}
	webEvidence := make(map[string]observedEvidence)
	tlsEvidence := make(map[string]observedEvidence)
	for _, fingerprint := range fingerprints {
		var observed observedEvidence
		var destination map[string]observedEvidence
		switch fingerprint.Category {
		case "web_endpoint":
			destination = webEvidence
		case "tls_endpoint":
			destination = tlsEvidence
		default:
			continue
		}
		observed = destination[fingerprint.Target]
		observed.ids = uniqueSorted(append(observed.ids, fingerprint.EvidenceIDs...))
		if observed.class == "" {
			observed.class = fingerprint.ConfidenceClass
		}
		destination[fingerprint.Target] = observed
	}
	type candidate struct {
		profile     profiles.Profile
		class       report.ConfidenceClass
		evidenceIDs []string
		reason      string
	}
	byID := make(map[string]*candidate)
	for _, profile := range registry.List() {
		var evidenceIDs []string
		var reason string
		class := report.ConfidenceUnknown
		switch profile.ID {
		case "web-application":
			for _, observed := range webEvidence {
				evidenceIDs = append(evidenceIDs, observed.ids...)
				class = observed.class
			}
			reason = "An authorized HTTP HEAD response confirmed a web endpoint; this profile checks general web perimeter metadata."
		case "https-landing":
			for _, observed := range tlsEvidence {
				evidenceIDs = append(evidenceIDs, observed.ids...)
				class = observed.class
			}
			reason = "An authorized TLS handshake observed this endpoint; this profile checks TLS and web perimeter metadata."
		}
		evidenceIDs = uniqueSorted(evidenceIDs)
		if len(evidenceIDs) == 0 {
			continue
		}
		byID[profile.ID] = &candidate{profile: profile, class: class, evidenceIDs: evidenceIDs, reason: reason}
	}
	result := make([]ProfileRecommendation, 0, len(byID))
	for _, entry := range byID {
		status := string(entry.profile.Status)
		class := entry.class
		result = append(result, ProfileRecommendation{
			ProfileID: entry.profile.ID, Name: entry.profile.Name, Status: status,
			ConfidenceClass: class, ConfidenceRationale: report.ConfidenceRationale(class),
			VerificationStatus: func() report.VerificationStatus {
				if class == report.ConfidenceVerified {
					return report.VerificationVerified
				}
				if class == report.ConfidenceUnknown {
					return report.VerificationUnknown
				}
				return report.VerificationUnverified
			}(),
			Reason:      entry.reason,
			EvidenceIDs: uniqueSorted(entry.evidenceIDs), Ready: status == string(profiles.StatusImplemented),
		})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ProfileID < result[j].ProfileID })
	return result
}
