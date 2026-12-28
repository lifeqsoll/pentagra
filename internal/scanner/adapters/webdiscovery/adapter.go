// Package webdiscovery implements bounded, in-process route inventory. It does
// not invoke Katana or another external crawler: each GET is authorized and
// pinned to an explicitly authorized resolved address immediately before dial.
package webdiscovery

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
	"golang.org/x/net/html"
	"penta/internal/authprofile"
	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/target"
)

const (
	moduleID                            = "web-route-discovery"
	authenticatedObservationModuleID    = "authenticated-web-observation"
	authenticatedObjectAccessModuleID   = "authenticated-object-access"
	authenticatedFunctionAccessModuleID = "authenticated-function-access"
	methodGET                           = http.MethodGet
	defaultMaxPages                     = 40
	maxPagesHardLimit                   = 250
	defaultMaxDepth                     = 2
	maxDepthHardLimit                   = 8
	defaultResponseBytes                = 1 << 20
	maxResponseBytes                    = 4 << 20
	maxOpenAPIOperations                = 2000
	maxRedirects                        = 4
	maxHTMLNodes                        = 12000
	maxHTMLItems                        = 2000
	maxOpenAPIPaths                     = 5000
	maxResponseHeader                   = 64 << 10
)

// Resolver is injectable so discovery can be tested with synthetic addresses.
type Resolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

// Adapter holds only bounded traversal controls. Non-positive values use
// defaults; values above hard limits are rejected before any network request.
type Adapter struct {
	Resolver           Resolver
	MaxPages           int
	MaxDepth           int
	MaxResponseBytes   int64
	ResponseHeaderWait time.Duration
	AuthProfile        *authprofile.Profile
	CredentialLookup   func(string) (string, bool)
}

type crawlItem struct {
	url   *url.URL
	depth int
}

type page struct {
	item      crawlItem
	status    int
	mediaType string
	body      []byte
}

type endpointMetadata struct {
	method          string
	path            string
	queryParameters []string
	status          int
	mediaType       string
	depth           int
	source          string
}

func (adapter Adapter) Run(ctx context.Context, task scanner.Task) scanner.ModuleResult {
	if ctx == nil {
		ctx = context.Background()
	}
	result := scanner.ModuleResult{Status: report.ExecutionCompleted}
	authenticated := task.ModuleID == authenticatedObservationModuleID || task.ModuleID == authenticatedObjectAccessModuleID || task.ModuleID == authenticatedFunctionAccessModuleID
	objectAccess := task.ModuleID == authenticatedObjectAccessModuleID
	functionAccess := task.ModuleID == authenticatedFunctionAccessModuleID
	validAction := task.Action == scope.ActionActive && !authenticated || task.Action == scope.ActionAuthenticated && authenticated
	validModule := task.ModuleID == moduleID || task.ModuleID == authenticatedObservationModuleID || objectAccess || functionAccess
	if !validModule || !validAction || task.Category != "http" || !strings.EqualFold(task.Method, methodGET) || !task.Target.Networkable() {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "route discovery requires a scoped active HTTP GET task"}
	}
	if authenticated && (adapter.AuthProfile == nil || adapter.AuthProfile.ID != task.AuthProfileID || adapter.CredentialLookup == nil || !hasActor(*adapter.AuthProfile, task.AuthActorID, task.AuthActorRole, task.AuthActorType)) {
		return scanner.ModuleResult{Status: report.ExecutionSkippedConfiguration, Reason: "authenticated route observation requires a valid runtime auth-profile actor"}
	}
	if task.Timeout <= 0 || task.Rate < 1 || task.Concurrency < 1 {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "route discovery requires a positive timeout, rate, and concurrency"}
	}
	port := task.Port
	if port == 0 {
		port = task.Target.EffectivePort()
	}
	if port < 1 || port > 65535 {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "route discovery requires an explicit authorized HTTP port"}
	}
	task.Port = port
	base, err := originURL(task.Target, port)
	if err != nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: "route discovery target has no supported HTTP origin"}
	}
	if authenticated && !authProfileMatchesOrigin(adapter.AuthProfile.Origin, base) {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "auth-profile origin does not match the selected web target"}
	}
	if err := authorizeGET(task, task.Target.Host, port, max(1, task.HostsRequested)); err != nil {
		return scanner.ModuleResult{Status: report.ExecutionDeniedScope, Reason: "route discovery target or GET method is outside the authorized scope"}
	}
	maxPages, maxDepth, maxBody, err := adapter.budgets()
	if err != nil {
		return scanner.ModuleResult{Status: report.ExecutionFailedStart, Reason: err.Error()}
	}
	probeCtx, cancel := context.WithTimeout(ctx, task.Timeout)
	defer cancel()

	addresses, status, reason := adapter.authorizedAddresses(probeCtx, task, task.Target.Host, port)
	if status != "" {
		return scanner.ModuleResult{Status: status, Reason: reason}
	}
	if objectAccess {
		return adapter.runAuthenticatedObjectAccess(probeCtx, task, base, addresses, maxBody)
	}
	if functionAccess {
		return adapter.runAuthenticatedFunctionAccess(probeCtx, task, base, addresses, maxBody)
	}
	origin := normalizedOrigin(base)
	queue := []crawlItem{{url: base, depth: 0}}
	queued := map[string]struct{}{requestKey(base): {}}
	fetched := make(map[string]struct{})
	partialReasons := make([]string, 0)
	if len(addresses) > 1 {
		partialReasons = append(partialReasons, fmt.Sprintf("only one of %d explicitly authorized resolved IP addresses was used for this route pass", len(addresses)))
	}
	pageCount := 0
	openAPIOperations := 0
	lastRequestAt := time.Time{}

	for len(queue) > 0 {
		if probeCtx.Err() != nil {
			return interruptedResult(probeCtx, result, "route discovery")
		}
		item := queue[0]
		queue = queue[1:]
		if item.depth > maxDepth {
			partialReasons = appendOnce(partialReasons, "route discovery depth budget reached")
			continue
		}
		key := requestKey(item.url)
		if _, exists := fetched[key]; exists {
			continue
		}
		fetched[key] = struct{}{}
		if pageCount >= maxPages {
			partialReasons = appendOnce(partialReasons, "route discovery page budget reached")
			break
		}
		if normalizedOrigin(item.url) != origin {
			partialReasons = appendOnce(partialReasons, "external-origin route was discovered and skipped")
			appendSkippedCheck(&result, task, item.url, "external-origin route was not requested")
			continue
		}
		if shouldNotFetchURL(item.url) {
			appendSkippedCheck(&result, task, item.url, "potentially state-changing or object-specific GET route or parameter was inventoried but not fetched")
			addEndpoint(&result, task, endpointMetadata{method: methodGET, path: templatePath(item.url.Path), queryParameters: parseQueryNames(item.url), depth: item.depth, source: "same-origin-link", mediaType: ""})
			continue
		}
		responsePage, fetchStatus, fetchReason := adapter.fetchGET(probeCtx, task, item, addresses, maxBody, maxPages, &pageCount, &lastRequestAt, &result)
		if fetchStatus != "" {
			if fetchStatus == report.ExecutionFailedOutputLimit {
				appendSkippedCheck(&result, task, item.url, "response exceeded the route discovery body limit")
				partialReasons = appendOnce(partialReasons, fetchReason)
				continue
			}
			if fetchStatus == report.ExecutionDeniedScope {
				appendSkippedCheck(&result, task, item.url, "request or redirect was denied by scope")
				partialReasons = appendOnce(partialReasons, fetchReason)
				continue
			}
			if fetchStatus == report.ExecutionFailedStart {
				appendFailedCheck(&result, item.url, fetchReason)
				partialReasons = appendOnce(partialReasons, fetchReason)
				continue
			}
			return finishWithStatus(result, fetchStatus, fetchReason)
		}
		if responsePage == nil {
			appendFailedCheck(&result, item.url, "route discovery received no response metadata")
			partialReasons = appendOnce(partialReasons, "one or more HTTP requests returned no response metadata")
			continue
		}
		if responsePage.status >= 300 && responsePage.status < 400 {
			partialReasons = appendOnce(partialReasons, "redirect chain did not reach a final response within the redirect limit")
			appendSkippedCheck(&result, task, item.url, "redirect chain did not reach an authorized final response")
			continue
		}
		evidenceID := addEndpoint(&result, task, endpointMetadata{
			method: methodGET, path: templatePath(responsePage.item.url.Path), queryParameters: parseQueryNames(responsePage.item.url),
			status: responsePage.status, mediaType: responsePage.mediaType, depth: responsePage.item.depth, source: "bounded-get-crawl",
		})
		addCompletedCheck(&result, task, responsePage.item.url, pageCount, evidenceID)
		if looksLikeOpenAPIDocument(responsePage.body) || isSchemaCandidate(responsePage.mediaType, responsePage.item.url.Path) && !isHTMLMedia(responsePage.mediaType) {
			operations, parseErr := parseOpenAPI(responsePage.body)
			if parseErr != nil && !errors.Is(parseErr, errOpenAPIOperationLimit) {
				appendFailedCheck(&result, responsePage.item.url, "OpenAPI document metadata could not be parsed")
				partialReasons = appendOnce(partialReasons, "a discovered API description could not be parsed safely")
				continue
			}
			if errors.Is(parseErr, errOpenAPIOperationLimit) {
				partialReasons = appendOnce(partialReasons, "OpenAPI operation inventory limit reached")
			}
			for _, operation := range operations {
				if openAPIOperations >= maxOpenAPIOperations {
					partialReasons = appendOnce(partialReasons, "OpenAPI operation inventory limit reached")
					break
				}
				addOpenAPIOperation(&result, task, operation)
				openAPIOperations++
			}
			continue
		}
		if !isHTMLMedia(responsePage.mediaType) {
			continue
		}
		links, forms, parseErr := parseHTML(responsePage.body, responsePage.item.url)
		if parseErr != nil {
			partialReasons = appendOnce(partialReasons, "an HTML response could not be parsed within the discovery budget")
		}
		for _, form := range forms {
			if normalizedOrigin(form.url) != origin {
				partialReasons = appendOnce(partialReasons, "external-origin form action was discovered and skipped")
				appendSkippedCheck(&result, task, form.url, "external-origin form action was not requested")
				continue
			}
			addForm(&result, task, form, responsePage.item.depth)
		}
		for _, link := range links {
			if normalizedOrigin(link.url) != origin {
				partialReasons = appendOnce(partialReasons, "external-origin route was discovered and skipped")
				appendSkippedCheck(&result, task, link.url, "external-origin link was not requested")
				continue
			}
			addEndpoint(&result, task, endpointMetadata{method: methodGET, path: templatePath(link.url.Path), queryParameters: parseQueryNames(link.url), depth: responsePage.item.depth + 1, source: "same-origin-link"})
			if shouldNotFetchURL(link.url) {
				appendSkippedCheck(&result, task, link.url, "potentially state-changing or object-specific GET route or parameter was inventoried but not fetched")
				continue
			}
			queueScopedURL(&queue, queued, link.url, responsePage.item.depth+1, maxDepth, &partialReasons, &result)
		}
	}

	if len(partialReasons) > 0 {
		result.Status = report.ExecutionPartial
		result.Reason = strings.Join(partialReasons, "; ")
	}
	return result
}

func (adapter Adapter) budgets() (int, int, int64, error) {
	pages := adapter.MaxPages
	if pages <= 0 {
		pages = defaultMaxPages
	}
	depth := adapter.MaxDepth
	if depth <= 0 {
		depth = defaultMaxDepth
	}
	body := adapter.MaxResponseBytes
	if body <= 0 {
		body = defaultResponseBytes
	}
	if pages > maxPagesHardLimit || depth > maxDepthHardLimit || body > maxResponseBytes {
		return 0, 0, 0, errors.New("route discovery budgets exceed hard safety limits")
	}
	return pages, depth, body, nil
}

func (adapter Adapter) authorizedAddresses(ctx context.Context, task scanner.Task, host string, port int) ([]netip.Addr, report.ExecutionStatus, string) {
	if err := authorizeGET(task, host, port, max(1, task.HostsRequested)); err != nil {
		return nil, report.ExecutionDeniedScope, "route discovery request is outside the authorized scope"
	}
	addresses := []netip.Addr(nil)
	if address, err := netip.ParseAddr(host); err == nil {
		addresses = []netip.Addr{address.Unmap()}
	} else {
		resolver := adapter.Resolver
		if resolver == nil {
			resolver = net.DefaultResolver
		}
		resolved, err := resolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			if ctx.Err() != nil {
				return nil, contextStatus(ctx), "route discovery stopped while resolving an authorized host"
			}
			return nil, report.ExecutionFailedStart, "route discovery could not resolve an authorized host"
		}
		addresses = resolved
	}
	unique := make(map[netip.Addr]struct{}, len(addresses))
	for _, address := range addresses {
		if !address.IsValid() {
			return nil, report.ExecutionDeniedScope, "DNS answers included an invalid IP address"
		}
		address = address.Unmap()
		if err := authorizeGET(task, address.String(), port, max(1, task.HostsRequested)+len(unique)); err != nil {
			return nil, report.ExecutionDeniedScope, "DNS answers included an IP address outside the authorized scope"
		}
		unique[address] = struct{}{}
	}
	if len(unique) == 0 {
		return nil, report.ExecutionDeniedScope, "DNS answers did not include an explicitly authorized IP address"
	}
	if task.MaxResolvedAddresses > 0 && len(unique) > task.MaxResolvedAddresses {
		return nil, report.ExecutionDeniedScope, "resolved address set exceeded its per-task host budget"
	}
	addresses = addresses[:0]
	for address := range unique {
		addresses = append(addresses, address)
	}
	sort.Slice(addresses, func(i, j int) bool { return addresses[i].Less(addresses[j]) })
	return addresses, "", ""
}

func (adapter Adapter) fetchGET(ctx context.Context, task scanner.Task, item crawlItem, addresses []netip.Addr, maxBody int64, maxPages int, pageCount *int, lastRequestAt *time.Time, result *scanner.ModuleResult) (*page, report.ExecutionStatus, string) {
	current := item.url
	for redirects := 0; redirects <= maxRedirects; redirects++ {
		if *pageCount >= maxPages {
			return nil, report.ExecutionPartial, "route discovery page budget reached while following a redirect"
		}
		if normalizedOrigin(current) != normalizedOrigin(mustOrigin(task.Target, task.Port)) {
			return nil, report.ExecutionDeniedScope, "route discovery refused a redirect outside the initial origin"
		}
		if err := authorizeGET(task, current.Hostname(), effectivePort(current), max(1, task.HostsRequested)); err != nil {
			return nil, report.ExecutionDeniedScope, "route discovery refused a redirect outside the authorized scope"
		}
		requestURL := withoutQueryAndFragment(current)
		if err := waitForRequest(ctx, task.Rate, *lastRequestAt); err != nil {
			return nil, contextStatus(ctx), "route discovery stopped while waiting for the shared rate gate"
		}
		response, err := adapter.doPinnedGET(ctx, task, requestURL, addresses, maxBody)
		*pageCount = *pageCount + 1
		*lastRequestAt = time.Now()
		if err != nil {
			if ctx.Err() != nil {
				return nil, contextStatus(ctx), "route discovery GET was cancelled or timed out"
			}
			if errors.Is(err, errResponseTooLarge) {
				return nil, report.ExecutionFailedOutputLimit, "route discovery response exceeded its configured body limit"
			}
			return nil, report.ExecutionFailedStart, "route discovery GET request failed"
		}
		if response.StatusCode < 300 || response.StatusCode >= 400 {
			return &page{item: crawlItem{url: requestURL, depth: item.depth}, status: response.StatusCode, mediaType: response.MediaType, body: response.Body}, "", ""
		}
		if response.Redirect == "" || redirects == maxRedirects {
			appendSkippedCheck(result, task, current, "redirect chain did not reach an authorized final response")
			return nil, report.ExecutionPartial, "route discovery stopped at a missing or overlong redirect chain"
		}
		next, parseErr := requestURL.Parse(response.Redirect)
		if parseErr != nil {
			appendSkippedCheck(result, task, requestURL, "redirect destination could not be parsed safely")
			return nil, report.ExecutionDeniedScope, "route discovery refused a redirect outside the initial origin"
		}
		if next.User != nil || (next.Scheme != "http" && next.Scheme != "https") || normalizedOrigin(next) != normalizedOrigin(requestURL) {
			appendSkippedCheck(result, task, next, "redirect destination was outside the authorized origin")
			return nil, report.ExecutionDeniedScope, "route discovery refused a redirect outside the initial origin"
		}
		if shouldNotFetchURL(next) {
			appendSkippedCheck(result, task, next, "potentially state-changing or object-specific redirect was not requested")
			return nil, report.ExecutionPartial, "route discovery skipped a potentially state-changing or object-specific redirect"
		}
		if err := authorizeGET(task, next.Hostname(), effectivePort(next), max(1, task.HostsRequested)); err != nil {
			appendSkippedCheck(result, task, next, "redirect destination was outside the authorized scope")
			return nil, report.ExecutionDeniedScope, "route discovery refused a redirect outside the authorized scope"
		}
		current = next
	}
	return nil, report.ExecutionPartial, "route discovery redirect limit reached"
}

type safeResponse struct {
	StatusCode int
	MediaType  string
	Redirect   string
	Body       []byte
}

var errResponseTooLarge = errors.New("response too large")

func (adapter Adapter) doPinnedGET(ctx context.Context, task scanner.Task, endpoint *url.URL, addresses []netip.Addr, maxBody int64) (safeResponse, error) {
	if len(addresses) == 0 {
		return safeResponse{}, errors.New("no authorized address")
	}
	address := addresses[0].Unmap()
	port := effectivePort(endpoint)
	if err := authorizeGET(task, endpoint.Hostname(), port, max(1, task.HostsRequested)); err != nil {
		return safeResponse{}, err
	}
	if err := authorizeGET(task, address.String(), port, max(1, task.HostsRequested)); err != nil {
		return safeResponse{}, err
	}
	timeout := adapter.ResponseHeaderWait
	if timeout <= 0 || timeout > 10*time.Second {
		timeout = 5 * time.Second
	}
	transport := &http.Transport{
		Proxy: nil, DisableKeepAlives: true, DisableCompression: true,
		MaxConnsPerHost: 1, MaxResponseHeaderBytes: maxResponseHeader, ResponseHeaderTimeout: timeout,
		DialContext: func(dialCtx context.Context, network, _ string) (net.Conn, error) {
			if network != "tcp" || authorizeGET(task, endpoint.Hostname(), port, max(1, task.HostsRequested)) != nil || authorizeGET(task, address.String(), port, max(1, task.HostsRequested)) != nil {
				return nil, errors.New("route discovery dial was denied by scope")
			}
			return (&net.Dialer{}).DialContext(dialCtx, "tcp", net.JoinHostPort(address.String(), strconv.Itoa(port)))
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return safeResponse{}, errors.New("route discovery request could not be constructed")
	}
	request.Header.Set("Accept", "text/html, application/json, application/yaml, text/yaml;q=0.9, */*;q=0.1")
	request.Header.Set("Accept-Encoding", "identity")
	request.Header.Set("User-Agent", "PENTAGRA-route-discovery")
	if task.ModuleID == authenticatedObservationModuleID || task.ModuleID == authenticatedObjectAccessModuleID || task.ModuleID == authenticatedFunctionAccessModuleID {
		if err := adapter.AuthProfile.ApplyReadOnlyCredentials(task.AuthActorID, request, adapter.CredentialLookup); err != nil {
			return safeResponse{}, errors.New("auth-profile credentials could not be applied to the scoped request")
		}
	}
	response, err := client.Do(request)
	if err != nil {
		return safeResponse{}, err
	}
	defer response.Body.Close()
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	result := safeResponse{StatusCode: response.StatusCode, MediaType: strings.ToLower(mediaType), Redirect: response.Header.Get("Location")}
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return result, nil
	}
	if response.ContentLength > maxBody {
		return safeResponse{}, errResponseTooLarge
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBody+1))
	if err != nil {
		return safeResponse{}, err
	}
	if int64(len(body)) > maxBody {
		return safeResponse{}, errResponseTooLarge
	}
	result.Body = body
	return result, nil
}

type discoveredLink struct {
	url *url.URL
}

type discoveredForm struct {
	url    *url.URL
	method string
	fields []formField
}

type formField struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Required bool   `json:"required"`
}

type htmlWalkItem struct {
	node      *html.Node
	depth     int
	formIndex int
}

func parseHTML(body []byte, base *url.URL) ([]discoveredLink, []discoveredForm, error) {
	root, err := html.Parse(strings.NewReader(string(body)))
	if err != nil {
		return nil, nil, err
	}
	links := make([]discoveredLink, 0)
	forms := make([]discoveredForm, 0)
	formFieldsSeen := make([]map[string]struct{}, 0)
	formFieldCapped := make([]bool, 0)
	seen := make(map[string]struct{})
	nodeCount := 0
	truncated := false
	stack := []htmlWalkItem{{node: root, formIndex: -1}}
	for len(stack) > 0 {
		item := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		node := item.node
		nodeCount++
		if nodeCount > maxHTMLNodes || item.depth > 128 || len(links)+len(forms) >= maxHTMLItems {
			truncated = true
			break
		}
		formIndex := item.formIndex
		if node.Type == html.ElementNode {
			if node.Data == "form" {
				action := ""
				method := http.MethodGet
				for _, attribute := range node.Attr {
					switch strings.ToLower(attribute.Key) {
					case "action":
						action = attribute.Val
					case "method":
						method = strings.ToUpper(strings.TrimSpace(attribute.Val))
					}
				}
				if method != http.MethodGet && method != http.MethodPost {
					method = "OTHER"
				}
				if actionURL, ok := resolveURL(base, action); ok {
					forms = append(forms, discoveredForm{url: actionURL, method: method})
					formFieldsSeen = append(formFieldsSeen, make(map[string]struct{}))
					formFieldCapped = append(formFieldCapped, false)
					formIndex = len(forms) - 1
				} else {
					formIndex = -1
				}
			}
			for _, attribute := range node.Attr {
				key := strings.ToLower(attribute.Key)
				if node.Data == "a" && key == "href" || node.Data == "area" && key == "href" || node.Data == "link" && key == "href" {
					if parsed, ok := resolveURL(base, attribute.Val); ok {
						key := requestKey(parsed) + "?" + strings.Join(parseQueryNames(parsed), ",")
						if _, exists := seen[key]; !exists {
							seen[key] = struct{}{}
							links = append(links, discoveredLink{url: parsed})
						}
					}
				}
			}
			if formIndex >= 0 && !formFieldCapped[formIndex] && (node.Data == "input" || node.Data == "select" || node.Data == "textarea" || node.Data == "button") {
				name, rawType := "", node.Data
				required := false
				for _, attribute := range node.Attr {
					switch strings.ToLower(attribute.Key) {
					case "name":
						name = sanitizeFormFieldName(attribute.Val)
					case "type":
						rawType = strings.ToLower(strings.TrimSpace(attribute.Val))
					case "required":
						required = true
					}
				}
				if name != "" {
					field := formField{Name: name, Type: safeControlType(node.Data, rawType), Required: required}
					key := field.Name + "\x00" + field.Type + "\x00" + strconv.FormatBool(field.Required)
					if _, exists := formFieldsSeen[formIndex][key]; !exists {
						if len(forms[formIndex].fields) >= 100 {
							formFieldCapped[formIndex] = true
							truncated = true
						} else {
							formFieldsSeen[formIndex][key] = struct{}{}
							forms[formIndex].fields = append(forms[formIndex].fields, field)
						}
					}
				}
			}
		}
		for child := node.LastChild; child != nil; child = child.PrevSibling {
			stack = append(stack, htmlWalkItem{node: child, depth: item.depth + 1, formIndex: formIndex})
		}
	}
	sort.Slice(links, func(i, j int) bool { return requestKey(links[i].url) < requestKey(links[j].url) })
	sort.Slice(forms, func(i, j int) bool {
		if requestKey(forms[i].url) == requestKey(forms[j].url) {
			return forms[i].method < forms[j].method
		}
		return requestKey(forms[i].url) < requestKey(forms[j].url)
	})
	if truncated {
		return links, forms, errors.New("HTML route metadata exceeded its node, depth, item, or form-field budget")
	}
	return links, forms, nil
}

func sanitizeFormFieldName(name string) string {
	name = boundedText(name, 128)
	if isCredentialQueryName(name) {
		return "[sensitive-parameter]"
	}
	return name
}

func safeControlType(element, raw string) string {
	if element == "select" || element == "textarea" {
		return element
	}
	switch raw {
	case "text", "password", "email", "search", "number", "tel", "url", "checkbox", "radio", "hidden", "file", "date", "datetime-local", "month", "time", "week", "color", "range", "submit", "reset", "button":
		return raw
	default:
		return "other"
	}
}

type openAPIOperation struct {
	path            string
	method          string
	parameters      []string
	parameterPlaces []string
	requestTypes    []string
}

var errOpenAPIOperationLimit = errors.New("OpenAPI operation inventory limit reached")

func parseOpenAPI(body []byte) ([]openAPIOperation, error) {
	var document map[string]any
	if err := json.Unmarshal(body, &document); err != nil {
		var node yaml.Node
		decoder := yaml.NewDecoder(bytes.NewReader(body))
		if err := decoder.Decode(&node); err != nil || hasYAMLAliasOrTooManyNodes(&node) {
			return nil, errors.New("unsupported API description encoding")
		}
		var extra yaml.Node
		if err := decoder.Decode(&extra); err != io.EOF {
			return nil, errors.New("multiple API description documents are not supported")
		}
		if err := node.Decode(&document); err != nil {
			return nil, errors.New("API description metadata could not be decoded")
		}
	}
	if document == nil || (stringValue(document["openapi"]) == "" && stringValue(document["swagger"]) == "") {
		return nil, errors.New("document is not an OpenAPI or Swagger description")
	}
	paths, ok := document["paths"].(map[string]any)
	if !ok {
		return nil, errors.New("API description has no bounded paths map")
	}
	if len(paths) > maxOpenAPIPaths {
		return nil, errors.New("API description exceeded its path inventory limit")
	}
	pathNames := make([]string, 0, len(paths))
	for pathName := range paths {
		if validSchemaPath(pathName) {
			pathNames = append(pathNames, pathName)
		}
	}
	sort.Strings(pathNames)
	operations := make([]openAPIOperation, 0)
	for _, pathName := range pathNames {
		pathItem, ok := paths[pathName].(map[string]any)
		if !ok {
			continue
		}
		methods := make([]string, 0)
		for key, value := range pathItem {
			if _, ok := value.(map[string]any); ok && isOperationMethod(key) {
				methods = append(methods, strings.ToUpper(key))
			}
		}
		sort.Strings(methods)
		for _, method := range methods {
			if len(operations) >= maxOpenAPIOperations {
				return operations, errOpenAPIOperationLimit
			}
			operationMap, _ := pathItem[strings.ToLower(method)].(map[string]any)
			parameters := mergeParameterMetadata(pathItem["parameters"], operationMap["parameters"])
			requestTypes := contentTypes(operationMap["requestBody"])
			operations = append(operations, openAPIOperation{path: pathName, method: method, parameters: parameters.names, parameterPlaces: parameters.places, requestTypes: requestTypes})
		}
	}
	return operations, nil
}

type parametersMetadata struct{ names, places []string }

func mergeParameterMetadata(groups ...any) parametersMetadata {
	names, places := make(map[string]struct{}), make(map[string]struct{})
	for _, group := range groups {
		items, _ := group.([]any)
		for _, item := range items {
			parameter, _ := item.(map[string]any)
			name := boundedText(stringValue(parameter["name"]), 128)
			place := boundedText(stringValue(parameter["in"]), 16)
			if name == "" || (place != "path" && place != "query" && place != "header" && place != "cookie") {
				continue
			}
			if isCredentialQueryName(name) {
				name = "[sensitive-parameter]"
			}
			names[place+":"+name] = struct{}{}
			places[place] = struct{}{}
		}
	}
	return parametersMetadata{names: sortedKeys(names), places: sortedKeys(places)}
}

func contentTypes(raw any) []string {
	body, _ := raw.(map[string]any)
	content, _ := body["content"].(map[string]any)
	result := make([]string, 0, len(content))
	for contentType := range content {
		if strings.Contains(contentType, "/") && len(contentType) <= 96 {
			result = append(result, strings.ToLower(contentType))
		}
	}
	sort.Strings(result)
	return result
}

func addEndpoint(result *scanner.ModuleResult, task scanner.Task, metadata endpointMetadata) string {
	path := templatePath(metadata.path)
	params := uniqueSorted(metadata.queryParameters)
	method := strings.ToUpper(strings.TrimSpace(metadata.method))
	if method == "" {
		method = http.MethodGet
	}
	actorID := actorDimension(task)
	id := stableID("web-route", task.Target.Host, strconv.Itoa(task.Port), method, path, actorID)
	for _, existing := range result.Assets {
		if existing.ID == id {
			if prior, ok := existing.Metadata["query_parameters"].([]string); ok {
				params = uniqueSorted(append(params, prior...))
			}
			if metadata.status == 0 && metadataInt(existing.Metadata["status"]) > 0 {
				metadata.status = metadataInt(existing.Metadata["status"])
				metadata.mediaType, _ = existing.Metadata["content_type"].(string)
				metadata.depth = metadataInt(existing.Metadata["depth"])
				metadata.source, _ = existing.Metadata["source"].(string)
			}
			break
		}
	}
	content := map[string]any{
		"method": method, "path": path, "query_parameters": params,
		"status": metadata.status, "content_type": metadata.mediaType,
		"depth": metadata.depth, "source": metadata.source,
	}
	if actorID != "" {
		content["actor_id"] = actorID
	}
	evidenceID := stableID("web-route-evidence", id)
	encoded, _ := json.Marshal(content)
	sourceTool := routeSourceTool(task)
	evidence := report.Evidence{
		ID: evidenceID, Kind: "web_route_metadata", SourceTool: sourceTool,
		Summary: "Bounded GET discovery recorded route metadata without storing page content",
		Content: string(encoded), CollectedAt: time.Now().UTC(),
	}
	asset := report.Asset{
		ID: id, Type: "web_endpoint", Name: actorName(task, method+" "+path),
		Address: safeAssetAddress(task.Target, task.Port, path),
		Source:  sourceTool, Confidence: 0.7,
		ConfidenceClass: report.ConfidenceInferred, VerificationStatus: report.VerificationUnverified,
		EvidenceIDs: []string{evidenceID}, Metadata: content,
	}
	evidenceIndex, assetIndex := -1, -1
	for index := range result.Evidence {
		if result.Evidence[index].ID == evidenceID {
			evidenceIndex = index
			break
		}
	}
	for index := range result.Assets {
		if result.Assets[index].ID == id {
			assetIndex = index
			break
		}
	}
	if evidenceIndex >= 0 {
		result.Evidence[evidenceIndex] = evidence
	} else {
		result.Evidence = append(result.Evidence, evidence)
	}
	if assetIndex >= 0 {
		result.Assets[assetIndex] = asset
	} else {
		result.Assets = append(result.Assets, asset)
	}
	return evidenceID
}

func metadataInt(value any) int {
	result, _ := value.(int)
	return result
}

func addForm(result *scanner.ModuleResult, task scanner.Task, form discoveredForm, depth int) {
	if form.url == nil {
		return
	}
	method := strings.ToUpper(strings.TrimSpace(form.method))
	if method == "" {
		method = http.MethodGet
	}
	path := templatePath(form.url.Path)
	params := parseQueryNames(form.url)
	actorID := actorDimension(task)
	id := stableID("web-form", task.Target.Host, strconv.Itoa(task.Port), method, path, strings.Join(params, ","), formFieldsSignature(form.fields), actorID)
	if hasAsset(result, id) {
		return
	}
	content := map[string]any{"method": method, "path": path, "query_parameters": params, "fields": append([]formField(nil), form.fields...), "depth": depth, "source": "html-form"}
	if actorID != "" {
		content["actor_id"] = actorID
	}
	evidenceID := stableID("web-form-evidence", id)
	encoded, _ := json.Marshal(content)
	result.Evidence = append(result.Evidence, report.Evidence{
		ID: evidenceID, Kind: "web_form_metadata", SourceTool: routeSourceTool(task),
		Summary: "Form action metadata was extracted from a fetched page; the form was not submitted",
		Content: string(encoded), CollectedAt: time.Now().UTC(),
	})
	result.Assets = append(result.Assets, report.Asset{
		ID: id, Type: "web_form", Name: actorName(task, method+" "+path),
		Address: safeAssetAddress(task.Target, task.Port, path),
		Source:  routeSourceTool(task), Confidence: 0.7,
		ConfidenceClass: report.ConfidenceInferred, VerificationStatus: report.VerificationUnverified,
		EvidenceIDs: []string{evidenceID}, Metadata: content,
	})
}

func formFieldsSignature(fields []formField) string {
	canonical := append([]formField(nil), fields...)
	sort.Slice(canonical, func(i, j int) bool {
		if canonical[i].Name != canonical[j].Name {
			return canonical[i].Name < canonical[j].Name
		}
		if canonical[i].Type != canonical[j].Type {
			return canonical[i].Type < canonical[j].Type
		}
		return !canonical[i].Required && canonical[j].Required
	})
	encoded, _ := json.Marshal(canonical)
	return string(encoded)
}

func addOpenAPIOperation(result *scanner.ModuleResult, task scanner.Task, operation openAPIOperation) {
	path := templatePath(operation.path)
	method := strings.ToUpper(operation.method)
	parameters := uniqueSorted(operation.parameters)
	requestTypes := uniqueSorted(operation.requestTypes)
	actorID := actorDimension(task)
	content := map[string]any{"method": method, "path": path, "parameters": parameters, "parameter_locations": uniqueSorted(operation.parameterPlaces), "request_content_types": requestTypes, "source": "openapi"}
	if actorID != "" {
		content["actor_id"] = actorID
	}
	id := stableID("openapi-operation", task.Target.Host, strconv.Itoa(task.Port), method, path, strings.Join(parameters, ","), actorID)
	if hasAsset(result, id) {
		return
	}
	evidenceID := stableID("openapi-operation-evidence", id)
	encoded, _ := json.Marshal(content)
	result.Evidence = append(result.Evidence, report.Evidence{
		ID: evidenceID, Kind: "openapi_operation_metadata", SourceTool: routeSourceTool(task),
		Summary: "Operation was inventoried from a bounded API description and was not invoked",
		Content: string(encoded), CollectedAt: time.Now().UTC(),
	})
	result.Assets = append(result.Assets, report.Asset{
		ID: id, Type: "api_operation", Name: actorName(task, method+" "+path),
		Address: safeAssetAddress(task.Target, task.Port, path),
		Source:  routeSourceTool(task), Confidence: 0.9,
		ConfidenceClass: report.ConfidenceInferred, VerificationStatus: report.VerificationUnverified,
		EvidenceIDs: []string{evidenceID}, Metadata: content,
	})
}

func addCompletedCheck(result *scanner.ModuleResult, task scanner.Task, endpoint *url.URL, ordinal int, evidenceID string) {
	name := actorName(task, "GET "+templatePath(endpoint.Path))
	result.Checks = append(result.Checks, report.CheckResult{
		ID: stableID("web-route-check", task.ID, strconv.Itoa(ordinal), requestKey(endpoint)), Name: name,
		ModuleID: task.ModuleID, Required: true, Status: report.CheckCompleted,
		EvidenceIDs: []string{evidenceID},
	})
}

func appendSkippedCheck(result *scanner.ModuleResult, task scanner.Task, endpoint *url.URL, reason string) {
	evidenceID := addSkippedRouteEvidence(result, endpoint, reason)
	evidenceIDs := []string(nil)
	if evidenceID != "" {
		evidenceIDs = []string{evidenceID}
	}
	parameterNames := parseQueryNames(endpoint)
	result.Checks = append(result.Checks, report.CheckResult{
		ID: stableID("web-route-skipped", task.ID, requestKey(endpoint), strings.Join(parameterNames, ","), reason), Name: actorName(task, "Discovered route was not requested"),
		ModuleID: task.ModuleID, Required: false, Status: report.CheckSkipped, SkipReason: reason, EvidenceIDs: evidenceIDs,
	})
}

func addSkippedRouteEvidence(result *scanner.ModuleResult, endpoint *url.URL, reason string) string {
	if endpoint == nil {
		return ""
	}
	parameters := parseQueryNames(endpoint)
	evidenceID := stableID("web-route-skipped-evidence", requestKey(endpoint), strings.Join(parameters, ","), reason)
	for _, evidence := range result.Evidence {
		if evidence.ID == evidenceID {
			return evidenceID
		}
	}
	content := map[string]any{
		"origin": boundedText(security.Redact(normalizedOrigin(endpoint)), 256),
		"path":   templatePath(endpoint.Path), "query_parameters": parameters,
		"skip_reason": boundedText(security.Redact(reason), 256),
	}
	encoded, _ := json.Marshal(content)
	result.Evidence = append(result.Evidence, report.Evidence{
		ID: evidenceID, Kind: "web_route_skipped_metadata", SourceTool: "PENTAGRA built-in route discovery",
		Summary: "A discovered route was skipped by the route discovery safety policy",
		Content: string(encoded), CollectedAt: time.Now().UTC(),
	})
	return evidenceID
}

func appendFailedCheck(result *scanner.ModuleResult, endpoint *url.URL, reason string) {
	result.Checks = append(result.Checks, report.CheckResult{
		ID: stableID("web-route-failed", requestKey(endpoint), reason), Name: "Discovered route metadata",
		ModuleID: moduleID, Required: true, Status: report.CheckFailed,
		ErrorCode: string(report.ErrorOutputInvalid), ErrorMessage: security.Redact(reason),
	})
}

func queueScopedURL(queue *[]crawlItem, queued map[string]struct{}, raw *url.URL, depth, maxDepth int, reasons *[]string, result *scanner.ModuleResult) {
	if depth > maxDepth {
		*reasons = appendOnce(*reasons, "route discovery depth budget reached")
		return
	}
	if raw == nil {
		return
	}
	clean := withoutQueryAndFragment(raw)
	key := requestKey(clean)
	if _, exists := queued[key]; exists {
		return
	}
	queued[key] = struct{}{}
	*queue = append(*queue, crawlItem{url: clean, depth: depth})
}

func authorizeGET(task scanner.Task, host string, port, hosts int) error {
	return task.AuthorizedScope.Authorize(scope.Request{Host: host, Port: port, Action: task.Action, Category: "http", Method: http.MethodGet, Rate: task.Rate, Concurrency: task.Concurrency, HostsRequested: max(1, hosts), At: time.Now()})
}

func hasActor(profile authprofile.Profile, actorID, role, authType string) bool {
	for _, actor := range profile.Actors {
		if actor.ID == actorID && actor.Role == role && actor.Auth.Type == authType {
			return actor.Auth.Type == "bearer-env" || actor.Auth.Type == "cookie-env"
		}
	}
	return false
}

func authProfileMatchesOrigin(raw string, endpoint *url.URL) bool {
	profileOrigin, err := url.Parse(raw)
	return err == nil && profileOrigin.User == nil && normalizedOrigin(profileOrigin) == normalizedOrigin(endpoint)
}

func actorDimension(task scanner.Task) string {
	if task.ModuleID == authenticatedObservationModuleID {
		return task.AuthActorID
	}
	return ""
}

func actorName(task scanner.Task, name string) string {
	if actorID := actorDimension(task); actorID != "" {
		return "Actor " + actorID + " — " + name
	}
	return name
}

func routeSourceTool(task scanner.Task) string {
	if actorDimension(task) != "" {
		return "PENTAGRA authenticated route observation"
	}
	return "PENTAGRA built-in route discovery"
}

func originURL(endpoint target.Target, port int) (*url.URL, error) {
	scheme := strings.ToLower(strings.TrimSpace(endpoint.Scheme))
	if scheme == "" {
		if port == 443 {
			scheme = "https"
		} else if port == 80 {
			scheme = "http"
		}
	}
	if scheme != "http" && scheme != "https" {
		return nil, errors.New("unsupported scheme")
	}
	host := endpoint.Host
	if host == "" || strings.ContainsAny(host, "@/?#") {
		return nil, errors.New("invalid host")
	}
	return &url.URL{Scheme: scheme, Host: net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port)), Path: "/"}, nil
}

func mustOrigin(endpoint target.Target, port int) *url.URL {
	value, _ := originURL(endpoint, port)
	return value
}

func normalizedOrigin(endpoint *url.URL) string {
	if endpoint == nil {
		return ""
	}
	return strings.ToLower(endpoint.Scheme) + "://" + strings.ToLower(endpoint.Hostname()) + ":" + strconv.Itoa(effectivePort(endpoint))
}

func effectivePort(endpoint *url.URL) int {
	if endpoint == nil {
		return 0
	}
	if port, err := strconv.Atoi(endpoint.Port()); err == nil && port > 0 {
		return port
	}
	if strings.EqualFold(endpoint.Scheme, "https") {
		return 443
	}
	return 80
}

func resolveURL(base *url.URL, raw string) (*url.URL, bool) {
	value := strings.TrimSpace(raw)
	if value == "" || len(value) > 4096 || strings.HasPrefix(value, "#") {
		return nil, false
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.User != nil {
		return nil, false
	}
	resolved := base.ResolveReference(parsed)
	if resolved.User != nil || (resolved.Scheme != "http" && resolved.Scheme != "https") || resolved.Hostname() == "" {
		return nil, false
	}
	resolved.Fragment = ""
	resolved.RawFragment = ""
	return resolved, true
}

func withoutQueryAndFragment(endpoint *url.URL) *url.URL {
	clone := *endpoint
	clone.RawQuery = ""
	clone.ForceQuery = false
	clone.Fragment = ""
	clone.RawFragment = ""
	return &clone
}

func requestKey(endpoint *url.URL) string {
	if endpoint == nil {
		return ""
	}
	clean := withoutQueryAndFragment(endpoint)
	path := clean.EscapedPath()
	if path == "" {
		path = "/"
	}
	return normalizedOrigin(clean) + path
}

func queryParameterNames(endpoint *url.URL) []string {
	if endpoint == nil {
		return nil
	}
	query, err := url.ParseQuery(endpoint.RawQuery)
	if err != nil {
		return nil
	}
	result := make([]string, 0, len(query))
	for name := range query {
		name = boundedText(name, 128)
		if name != "" {
			result = append(result, name)
		}
	}
	sort.Strings(result)
	return result
}

func templatePath(path string) string {
	if path == "" {
		return "/"
	}
	if len(path) > 2048 {
		return "/[redacted-route]"
	}
	parts := strings.Split(path, "/")
	for index, part := range parts {
		if looksLikeObjectID(part) {
			parts[index] = "{id}"
		} else if index > 0 && sensitivePathKey(parts[index-1]) {
			parts[index] = "{redacted}"
		}
	}
	value := strings.Join(parts, "/")
	if !strings.HasPrefix(value, "/") {
		value = "/" + value
	}
	return security.Redact(value)
}

func looksLikeObjectID(segment string) bool {
	segment = strings.TrimSpace(segment)
	if segment == "" || strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "}") {
		return false
	}
	if _, err := strconv.ParseUint(segment, 10, 64); err == nil {
		return true
	}
	compact := strings.ReplaceAll(strings.ToLower(segment), "-", "")
	if len(compact) == 32 {
		if _, err := hex.DecodeString(compact); err == nil {
			return true
		}
	}
	if len(segment) >= 32 && strings.ContainsAny(segment, "._~-+") {
		return true
	}
	if len(segment) >= 24 && hasMixedLettersAndDigits(segment) {
		return true
	}
	return false
}

func hasMixedLettersAndDigits(value string) bool {
	letters, digits := false, false
	for _, char := range value {
		if char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' {
			letters = true
		}
		if char >= '0' && char <= '9' {
			digits = true
		}
	}
	return letters && digits
}

func sensitivePathKey(segment string) bool {
	switch strings.ToLower(strings.TrimSpace(segment)) {
	case "token", "secret", "password", "passwd", "session", "auth", "credential", "key", "code", "invite":
		return true
	default:
		return false
	}
}

func shouldNotFetchPath(path string) bool {
	lower := strings.ToLower(path)
	for _, marker := range []string{"logout", "signout", "delete", "remove", "unsubscribe", "checkout", "purchase", "payment", "transfer", "send", "invite", "confirm", "activate"} {
		for _, segment := range strings.Split(lower, "/") {
			if segment == marker || strings.HasPrefix(segment, marker+"-") {
				return true
			}
		}
	}
	segments := strings.Split(path, "/")
	for index, segment := range segments {
		if looksLikeObjectID(segment) {
			return true
		}
		if index+1 < len(segments) && sensitivePathKey(segment) && strings.TrimSpace(segments[index+1]) != "" {
			return true
		}
	}
	return false
}

func shouldNotFetchURL(endpoint *url.URL) bool {
	if endpoint == nil || shouldNotFetchPath(endpoint.Path) {
		return true
	}
	query, err := url.ParseQuery(endpoint.RawQuery)
	if err != nil {
		return true
	}
	for name := range query {
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "logout", "signout", "delete", "remove", "unsubscribe", "checkout", "purchase", "payment", "transfer", "send", "invite", "confirm", "activate", "action", "operation", "op":
			return true
		}
	}
	return false
}

func isHTMLMedia(media string) bool {
	return media == "text/html" || media == "application/xhtml+xml" || media == ""
}

func isSchemaCandidate(media, path string) bool {
	lower := strings.ToLower(path)
	return media == "application/yaml" || media == "text/yaml" || strings.Contains(lower, "openapi") || strings.Contains(lower, "swagger") || strings.Contains(lower, "api-docs")
}

func looksLikeOpenAPIDocument(body []byte) bool {
	var document map[string]any
	if json.Unmarshal(body, &document) != nil {
		var node yaml.Node
		if yaml.Unmarshal(body, &node) != nil || hasYAMLAliasOrTooManyNodes(&node) || node.Decode(&document) != nil {
			return false
		}
	}
	return stringValue(document["openapi"]) != "" || stringValue(document["swagger"]) != ""
}

func hasYAMLAliasOrTooManyNodes(root *yaml.Node) bool {
	count := 0
	var visit func(*yaml.Node, int) bool
	visit = func(node *yaml.Node, depth int) bool {
		if node == nil {
			return false
		}
		count++
		if count > 10000 || depth > 128 || node.Kind == yaml.AliasNode || node.Anchor != "" {
			return true
		}
		for _, child := range node.Content {
			if visit(child, depth+1) {
				return true
			}
		}
		return false
	}
	return visit(root, 0)
}

func stringValue(value any) string {
	text, _ := value.(string)
	return strings.TrimSpace(text)
}

func validSchemaPath(path string) bool {
	return strings.HasPrefix(path, "/") && !strings.Contains(path, "//") && !strings.ContainsAny(path, "?#") && len(path) <= 2048
}

func isOperationMethod(method string) bool {
	switch strings.ToLower(method) {
	case "get", "head", "post", "put", "patch", "delete", "options", "trace":
		return true
	default:
		return false
	}
}

func safeAssetAddress(endpoint target.Target, port int, path string) string {
	origin, err := originURL(endpoint, port)
	if err != nil {
		return ""
	}
	origin.Path = templatePath(path)
	origin.RawPath = ""
	return security.Redact(origin.String())
}

func stableID(parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(digest[:12])
}

func hasAsset(result *scanner.ModuleResult, id string) bool {
	for _, asset := range result.Assets {
		if asset.ID == id {
			return true
		}
	}
	return false
}

func sortedKeys(values map[string]struct{}) []string {
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func uniqueSorted(values []string) []string {
	unique := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = boundedText(strings.TrimSpace(value), 128)
		if value != "" {
			unique[value] = struct{}{}
		}
	}
	return sortedKeys(unique)
}

func boundedText(value string, maxBytes int) string {
	value = strings.TrimSpace(security.Redact(value))
	if len(value) <= maxBytes {
		return value
	}
	return value[:maxBytes]
}

func appendOnce(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func waitForRequest(ctx context.Context, rate int, last time.Time) error {
	if paced, err := scanner.WaitForAdditionalRequest(ctx); paced || err != nil {
		return err
	}
	if last.IsZero() {
		return nil
	}
	delay := time.Second / time.Duration(rate)
	if delay <= 0 {
		return nil
	}
	remaining := delay - time.Since(last)
	if remaining <= 0 {
		return nil
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

func contextStatus(ctx context.Context) report.ExecutionStatus {
	if ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return report.ExecutionFailedTimeout
	}
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
		return report.ExecutionCancelled
	}
	return report.ExecutionFailedStart
}

func interruptedResult(ctx context.Context, result scanner.ModuleResult, phase string) scanner.ModuleResult {
	status := contextStatus(ctx)
	if status == report.ExecutionFailedStart {
		status = report.ExecutionFailedTimeout
	}
	result.Status = status
	if status == report.ExecutionCancelled {
		result.Reason = phase + " was cancelled; completed route metadata was retained"
	} else {
		result.Reason = phase + " reached its configured time budget; completed route metadata was retained"
	}
	return result
}

func finishWithStatus(result scanner.ModuleResult, status report.ExecutionStatus, reason string) scanner.ModuleResult {
	result.Status = status
	result.Reason = security.Redact(reason)
	return result
}

func isCredentialQueryName(name string) bool {
	lower := strings.ToLower(name)
	for _, marker := range []string{"token", "secret", "password", "passwd", "session", "auth", "code", "key", "credential"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func parseQueryNames(endpoint *url.URL) []string {
	result := queryParameterNames(endpoint)
	for index := range result {
		if isCredentialQueryName(result[index]) {
			result[index] = "[sensitive-parameter]"
		}
	}
	return uniqueSorted(result)
}
