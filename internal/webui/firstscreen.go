package webui

// FirstScreenViews lists the L0 read-contract paths, in the order the browser requests
// them, that the first screen of each page needs: Work (static/views/work.js) loads the
// board; Activity's feed (static/views/activity.js) loads team, which includes the
// decision and steer feed with its item references; Fleet (static/views/fleet.js)
// loads now and team; Insights' default section, efficiency
// (static/views/insights.js, static/views/efficiency.js), loads efficiency and goals.
//
// TestFirstScreenPayloadBudget reads this list rather than one typed into the test, so a
// changed or added first-screen read cannot drift from what gets budgeted there.
var FirstScreenViews = []string{
	"/api/v1/views/board",
	"/api/v1/views/team",
	"/api/v1/views/now",
	"/api/v1/views/efficiency",
	"/api/v1/views/goals",
}
