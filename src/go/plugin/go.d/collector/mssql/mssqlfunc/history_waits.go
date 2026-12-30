// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/waitcategory"
)

const (
	queryWaitsMethodID = "query-waits"
	queryWaitsFunction = "mssql:" + queryWaitsMethodID
	queryWaitsHelp     = "Which queries the sessions ran, and what they waited for. " +
		"Total Time adds up the time of all sessions, so it can be longer than the timeframe. " +
		"Dashboards that can draw a chart for a table show it as the average number of sessions that ran or waited. " +
		"All times are estimates from retained 10-second samples: a request counts for the whole time between two samples, so " +
		"a query that few samples contain can have had much more or less time. " +
		"A request without a wait counts as CPU: it runs, or waits for a CPU. Idle sessions and WAITFOR do not count. " +
		"A parallel query counts once, with what its workers do. In samples of earlier versions it mostly says Parallelism. " +
		"Blocking History has rows only for blockers that a sample found, and can count less for a blocker in a single sample, so its rows can add up to much less. " +
		"Query Store leaves out the time that a commit waits for the transaction log. " +
		"A step of a SQL Server Agent job can appear as two applications, one with the ID of the job and one with its name. " +
		queryTextWarning

	queryWaitsRows         = 200
	queryWaitsSeries       = 10
	queryWaitsDefaultRange = time.Hour
	queryWaitsTimeout      = 30 * time.Second

	paramQueryWaitsView = "view"
	// paramQueryWaitsQuery is not named "query": dashboards send the text of a search under that name.
	paramQueryWaitsQuery       = paramStatement
	paramQueryWaitsApplication = "application"

	queryWaitsAll = "all" // the choice of a filter that selects everything
	// queryWaitsNoQuery selects nothing. The dashboard offers a link on every row, and one without a query would open
	// all of them.
	queryWaitsNoQuery = "none"
	// queryWaitsFilterChoices is the number of queries and of applications that the filters offer.
	queryWaitsFilterChoices = 50
)

// IDs of the views.
const (
	queryWaitsByQuery    = "query"
	queryWaitsByCategory = "wait_category"
	queryWaitsByWaitType = "wait_type"
)

// queryWaitsView is a way to divide the time of the sessions.
type queryWaitsView struct {
	id, name string
	many     string // for notes
	help     string
	group    func(*sessionhistory.ActiveRequest) waitGroup
	// field is the field of Session History that has the value. It is empty when rows need more than one field.
	field string
}

var queryWaitsViews = func() []*queryWaitsView {
	value := func(value func(*sessionhistory.ActiveRequest) string) func(*sessionhistory.ActiveRequest) waitGroup {
		return func(r *sessionhistory.ActiveRequest) waitGroup {
			return waitGroup{
				value: value(r),
			}
		}
	}
	return []*queryWaitsView{
		{
			id:   queryWaitsByQuery,
			name: "Query",
			many: "queries",
			help: "Query text",
			group: func(r *sessionhistory.ActiveRequest) waitGroup {
				return waitGroup{
					query: r.Query,
				}
			},
		},
		{
			id:   queryWaitsByCategory,
			name: "Wait Category",
			many: "wait categories",
			help: "What the sessions waited for, as a group of wait types. CPU also has the sessions that ran.",
			group: value(func(r *sessionhistory.ActiveRequest) string {
				if r.WaitType == waitcategory.CPU { // not a wait type of SQL Server
					return waitcategory.CPU
				}
				return waitcategory.Of(r.WaitType)
			}),
		},
		{
			id:    queryWaitsByWaitType,
			name:  "Wait Type",
			many:  "wait types",
			help:  "Wait type of SQL Server, or CPU for sessions that ran or waited for a CPU",
			group: value(func(r *sessionhistory.ActiveRequest) string { return r.WaitType }),
		},
		{
			id:    "application",
			name:  "Application",
			many:  "applications",
			help:  "Application name from the connection string",
			group: value(func(r *sessionhistory.ActiveRequest) string { return r.Application }),
			field: sessionhistory.FieldApplication,
		},
		{
			id:    "host",
			name:  "Host",
			many:  "hosts",
			help:  "Name of the client computer, as the client reports it",
			group: value(func(r *sessionhistory.ActiveRequest) string { return r.Host }),
			field: sessionhistory.FieldHost,
		},
		{
			id:    "login",
			name:  "Login",
			many:  "logins",
			help:  "SQL Server login that the sessions run as",
			group: value(func(r *sessionhistory.ActiveRequest) string { return r.Login }),
			field: sessionhistory.FieldLogin,
		},
		{
			id:    "database",
			name:  "Database",
			many:  "databases",
			help:  "Database of the sessions",
			group: value(func(r *sessionhistory.ActiveRequest) string { return r.Query.Database }),
			field: sessionhistory.FieldDatabase,
		},
	}
}()

func queryWaitsFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             queryWaitsMethodID,
		Name:           "Query Waits",
		UpdateEvery:    60, // the width of the shortest bar
		Help:           queryWaitsHelp,
		ManagedInfo:    true,
		HasHistory:     true,
		AcceptedParams: []string{funcapi.ParamAfter, funcapi.ParamBefore},
	}
}

// queryWaitsParams returns the selectors after the one of the server.
func queryWaitsParams(queries, applications []funcapi.ParamOption) []funcapi.ParamConfig {
	views := make([]funcapi.ParamOption, len(queryWaitsViews))
	for i, view := range queryWaitsViews {
		views[i] = funcapi.ParamOption{
			ID:      view.id,
			Name:    view.name,
			Default: i == 0,
		}
	}
	all := func(name string) funcapi.ParamOption {
		return funcapi.ParamOption{
			ID:      queryWaitsAll,
			Name:    name,
			Default: true,
		}
	}
	return []funcapi.ParamConfig{
		{
			ID:         paramQueryWaitsView,
			Name:       "View By",
			Help:       "What the time is divided by. Each value has a row.",
			Options:    views,
			UniqueView: true,
		},
		{
			ID:   paramQueryWaitsQuery,
			Name: "Query",
			Help: fmt.Sprintf("Show a single query. The list has the %d queries with the most time in the timeframe.",
				queryWaitsFilterChoices),
			Options:         append([]funcapi.ParamOption{all("All queries")}, queries...),
			UniqueView:      true,
			DependsOn:       []string{paramServer},
			AcceptsUnlisted: true,
		},
		{
			ID:   paramQueryWaitsApplication,
			Name: "Application",
			Help: fmt.Sprintf("Show a single application. The list has the %d applications with the most time in the "+
				"timeframe.", queryWaitsFilterChoices),
			Options:         append([]funcapi.ParamOption{all("All applications")}, applications...),
			UniqueView:      true,
			DependsOn:       []string{paramServer},
			AcceptsUnlisted: true,
		},
	}
}

// queryOptionID and valueOptionID are the IDs of queries and values in selectors, charts and rows. They never look like
// the names with a meaning of their own, such as queryWaitsAll: applications can have any name.
func queryOptionID(q sessionhistory.QueryID) string {
	id, _ := json.Marshal([]string{q.Database, q.Hash, q.Command}) // cannot fail for strings
	return base64.RawURLEncoding.EncodeToString(id)
}

func valueOptionID(value string) string { return "=" + value }

func parseQueryOptionID(optionID string) (sessionhistory.QueryID, error) {
	var parts []string
	id, err := base64.RawURLEncoding.DecodeString(optionID)
	if err == nil {
		err = json.Unmarshal(id, &parts)
	}
	if err != nil || len(parts) != 3 {
		return sessionhistory.QueryID{}, errors.New("statement must be all or the ID of a query from the list")
	}
	return sessionhistory.QueryID{
		Database: parts[0],
		Hash:     parts[1],
		Command:  parts[2],
	}, nil
}

type queryWaitsRequest struct {
	view    *queryWaitsView
	filter  queryWaitsFilter
	nothing bool // the filter selects no query
}

func parseQueryWaitsRequest(params funcapi.RawParams) (queryWaitsRequest, error) {
	request := queryWaitsRequest{
		view: queryWaitsViews[0],
	}
	view, err := params.String(paramQueryWaitsView)
	if err != nil {
		return request, err
	}
	if view != "" {
		i := slices.IndexFunc(queryWaitsViews, func(v *queryWaitsView) bool { return v.id == view })
		if i < 0 {
			return request, fmt.Errorf("unknown view %q", view)
		}
		request.view = queryWaitsViews[i]
	}

	query, err := params.String(paramQueryWaitsQuery)
	if err != nil {
		return request, err
	}
	switch query {
	case "", queryWaitsAll:
	case queryWaitsNoQuery:
		request.nothing = true
	default:
		id, err := parseQueryOptionID(query)
		if err != nil {
			return request, err
		}
		request.filter.query = &id
	}

	application, err := params.String(paramQueryWaitsApplication)
	if err != nil {
		return request, err
	}
	if application != "" && application != queryWaitsAll {
		name, ok := strings.CutPrefix(application, "=")
		if !ok {
			return request, errors.New("application must be all, or = and the name of the application")
		}
		request.filter.application = &name
	}
	return request, nil
}

func queryWaits(ctx context.Context, req historyRequest) *funcapi.FunctionResponse {
	response := &funcapi.FunctionResponse{
		Status:         200,
		Help:           queryWaitsHelp,
		RequiredParams: append([]funcapi.ParamConfig{req.selector}, queryWaitsParams(nil, nil)...),
	}
	if req.Info {
		return response
	}
	request, err := parseQueryWaitsRequest(req.params)
	if err != nil {
		return funcapi.ErrorResponse(400, "%s", err)
	}
	now := time.Now().Truncate(time.Second) // a timeframe up to now is a whole number of seconds long, as the others
	after, before, err := requestedTimeRange(req.params, now, queryWaitsDefaultRange)
	if err != nil {
		return funcapi.ErrorResponse(400, "%s", err)
	}

	ctx, cancel := context.WithTimeout(ctx, queryWaitsTimeout)
	defer cancel()
	result, err := readQueryWaits(ctx, req.stream, request, after, earlier(before, now))
	if err != nil {
		return historyReadError(ctx, err, queryWaitsTimeout)
	}

	// Without a default sort column the dashboard keeps the order of the rows, see blockingHistory.
	columns := queryWaitsColumns(request.view)
	response.Columns, response.Data = buildTable(
		columns,
		result.rows,
		func(row *waitRow) string { return row.severity },
	)
	response.RowLinks = addQueryWaitsLinks(response.Columns, response.Data.([][]any), request, result)
	response.TimeChart = result.chart
	response.RequiredParams = append(
		[]funcapi.ParamConfig{req.selector},
		queryWaitsParams(result.queries, result.applications)...,
	)
	return response
}

type queryWaitsResult struct {
	sampled               *sessionhistory.SampledTime
	rows                  []*waitRow
	chart                 *funcapi.TimeChart
	queries, applications []funcapi.ParamOption
}

func readQueryWaits(
	ctx context.Context,
	stream *sessionhistory.Stream,
	request queryWaitsRequest,
	after, before time.Time,
) (*queryWaitsResult, error) {
	if err := stream.Flush(ctx); err != nil {
		return nil, err
	}
	sampled, err := stream.SampledTime(ctx, after, before)
	if err != nil {
		return nil, err
	}
	times := newWaitTimes(request.view, request.filter, newWaitBars(after, before), sampled.Samples)
	if !request.nothing {
		if err := sampled.ReadRequests(ctx, times.add); err != nil {
			return nil, err
		}
	}

	report := newQueryWaitsReport(times, request)
	if report.texts, err = sampled.QueryTexts(ctx, report.queriesToName()); err != nil {
		return nil, err
	}
	return &queryWaitsResult{
		sampled:      sampled,
		rows:         append(unsampledWaitRows(sampled.Unsampled), report.rows()...),
		chart:        report.chart(),
		queries:      report.queryOptions(),
		applications: report.applicationOptions(),
	}, nil
}

// queryWaitsReport turns the time that was added up into rows, bars and choices.
type queryWaitsReport struct {
	*waitTimes
	request queryWaitsRequest

	listed    []*waitLine // have a row each
	other     *waitLine   // the rest, nil without any
	notStored *waitLine
	total     time.Duration

	queryChoices       []sessionhistory.QueryID
	applicationChoices []string
	texts              map[sessionhistory.QueryID]string
}

func newQueryWaitsReport(times *waitTimes, request queryWaitsRequest) *queryWaitsReport {
	r := &queryWaitsReport{
		waitTimes: times,
		request:   request,
		listed:    times.ranked(),
		other:     times.dropped,
		notStored: times.notStored(),
	}
	if len(r.listed) > queryWaitsRows {
		if r.other == nil {
			r.other = newWaitLine(waitGroup{}, times.bars.count)
		}
		for _, line := range r.listed[queryWaitsRows:] {
			r.other.merge(line)
		}
		r.listed = r.listed[:queryWaitsRows]
	}
	for _, line := range r.listed {
		r.total += line.total
	}
	if r.other != nil {
		r.total += r.other.total
	}
	if !r.filtered() {
		r.total += r.notStored.total
	}

	r.queryChoices = firstChoices(times.queries.ranked(sessionhistory.QueryID.Compare), request.filter.query)
	r.applicationChoices = firstChoices(times.applications.ranked(strings.Compare), request.filter.application)
	return r
}

// filtered reports whether rows leave out sessions. Whether one that is not stored matches a filter is not known.
func (r *queryWaitsReport) filtered() bool { return r.request.nothing || r.filter.active() }

// firstChoices returns the first keys, and the selected one also when it is not among them.
func firstChoices[K comparable](keys []K, selected *K) []K {
	keys = keys[:min(len(keys), queryWaitsFilterChoices)]
	if selected != nil && !slices.Contains(keys, *selected) {
		keys = append(keys, *selected)
	}
	return keys
}

// queriesToName returns the queries that the response names, each with a sample that has its text.
func (r *queryWaitsReport) queriesToName() map[sessionhistory.QueryID]int {
	queries := make(map[sessionhistory.QueryID]int)
	add := func(query sessionhistory.QueryID, sample int) {
		if query.Hash != "" {
			queries[query] = sample
		}
	}
	for _, line := range r.listed {
		if r.view.id == queryWaitsByQuery {
			add(line.group.query, line.lastSample)
		} else if main := line.mainQuery(); main != nil {
			add(*main, line.queries.times[*main].sample)
		}
	}
	for _, query := range r.queryChoices {
		if seen, ok := r.queries.times[query]; ok {
			add(query, seen.sample)
		}
	}
	return queries
}

const unknownWaitValue = "[not known]"

func (r *queryWaitsReport) queryText(query sessionhistory.QueryID) string {
	return cmp.Or(r.texts[query], query.Hash, query.Command, unknownWaitValue)
}

func (r *queryWaitsReport) queryLabel(query sessionhistory.QueryID) string {
	label := oneLine(r.queryText(query), queryPlanLabelLength)
	if query.Database != "" {
		label += " · " + query.Database
	}
	return label
}

func (r *queryWaitsReport) queryOptions() []funcapi.ParamOption {
	options := make([]funcapi.ParamOption, 0, len(r.queryChoices)+1)
	for _, query := range r.queryChoices {
		options = append(options, funcapi.ParamOption{
			ID:   queryOptionID(query),
			Name: r.queryLabel(query),
		})
	}
	if r.request.nothing {
		options = append(options, funcapi.ParamOption{
			ID:   queryWaitsNoQuery,
			Name: "No query",
		})
	}
	return options
}

func (r *queryWaitsReport) applicationOptions() []funcapi.ParamOption {
	options := make([]funcapi.ParamOption, 0, len(r.applicationChoices))
	for _, application := range r.applicationChoices {
		options = append(options, funcapi.ParamOption{
			ID:   valueOptionID(application),
			Name: cmp.Or(application, unknownWaitValue),
		})
	}
	return options
}

// Names of the time that has no row or series of its own.
const (
	otherWaitsID       = "other"
	otherWaitsName     = "[other]"
	notStoredWaitsID   = "not_stored"
	notStoredWaitsName = "[not stored]"
)

func (r *queryWaitsReport) groupID(group waitGroup) string {
	if r.view.id == queryWaitsByQuery {
		return queryOptionID(group.query)
	}
	return valueOptionID(group.value)
}

// chart has the average number of sessions in each bar: their time in the bar, divided by the time of the bar that has
// samples. A bar without samples has no value.
func (r *queryWaitsReport) chart() *funcapi.TimeChart {
	chart := &funcapi.TimeChart{
		ID:       r.view.id,
		Name:     r.view.name,
		Title:    "Average number of sessions that ran or waited",
		Units:    "sessions",
		Start:    r.bars.start,
		BarWidth: r.bars.width,
		Bars:     r.bars.count,
	}
	add := func(id, name string, line *waitLine) {
		values := make([]float64, r.bars.count)
		for bar, recorded := range r.recorded {
			values[bar] = math.NaN()
			if recorded > 0 {
				values[bar] = float64(line.byBar[bar]) / float64(recorded)
			}
		}
		chart.Series = append(chart.Series, funcapi.TimeChartSeries{
			ID:     id,
			Name:   name,
			Values: values,
		})
	}

	shown := r.listed[:min(len(r.listed), queryWaitsSeries)]
	for _, line := range shown {
		name := cmp.Or(line.group.value, unknownWaitValue)
		if r.view.id == queryWaitsByQuery {
			name = r.queryLabel(line.group.query)
		}
		add(r.groupID(line.group), name, line)
	}
	rest := newWaitLine(waitGroup{}, r.bars.count)
	for _, line := range r.listed[len(shown):] {
		rest.merge(line)
	}
	if r.other != nil {
		rest.merge(r.other)
	}
	if rest.total > 0 {
		add(otherWaitsID, otherWaitsName, rest)
	}
	if !r.filtered() && r.notStored.total > 0 {
		add(notStoredWaitsID, notStoredWaitsName, r.notStored)
	}
	return chart
}
