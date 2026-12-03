package catalog

// FlightWaiters returns how many callers wait on the shared in-flight REST
// request for key ("table:" + TableRef.FullName() for FetchTable), or 0 when
// none is in flight. Tests wait on it instead of sleeping until concurrent
// callers have joined one request.
func (c *RestClient) FlightWaiters(key string) int {
	return c.flights.waiters(key)
}
