# Cachin

Cachin is a package for functional caching and memoization in Go.

To fetch, build and install from the GitHub source:

```sh
go get github.com/weave-lab/cachin
```

## cache
The cache package provides functionality for caching function results.
You can use these functions to cache function results both in memory and in an external data store.
Be aware that if you are caching large amounts of data with long TTLs you may run into OOM issues.

Cached functions may return expired data. When a refresh fails, `InMemory`, `OnDisk`, and `Func`
return the last cached value along with the function's error. If no value has been cached, they return
the zero value. `InMemoryWithRefresh` returns the last refresh error with its cached value. It is up
to the caller to decide whether stale data is safe to use.

Example 1: cache function results in memory. This makes repeatedly calling the GetTeams function much faster since
only the first call will result in a network call.
```go
// GetTeams gets a list of teams from an external api. The results will be cached in memory for
// at least one hour
var GetTeams = cache.InMemory(time.Hour, func(ctx context.Context) ([]Team, error) {
    client := &http.Client{}
    resp, err := client.Get("https://api.weavedev.net/teams")
    if err != nil {
        return nil, err
    }

    defer resp.Body.Close()
    body, err := io.ReadAll(resp.Body)
    if err != nil {
        return nil, err
    }

    var teams []Team
    err = json.Unmarshal(body, &teams)
    if err != nil {
        return nil, err
    }

    return teams, nil
})
```

Example 2: cache function results in memory and on disk.
Like example 1 this improves performance.
It also allows the cache to be restored across runs which can be useful for short-lived process like cron jobs or cli tools
```go
// GetTeams gets a list of teams from an external api. The results will be cached in memory for at least one hour.
// Additionally, the cache will be backed by the file system so it can be restored between program runs
var GetTeams = cache.OnDisk(filepath.Join("cache", "teams"), time.Hour, func(ctx context.Context) ([]Team, error) {
    client := &http.Client{}
    resp, err := client.Get("https://api.weavedev.net/teams")
    if err != nil {
        return nil, err
    }

    defer resp.Body.Close()
    body, err := io.ReadAll(resp.Body)
    if err != nil {
        return nil, err
    }

    var teams []Team
    err = json.Unmarshal(body, &teams)
    if err != nil {
        return nil, err
    }

    return teams, nil
})
```

### Background refresh

`InMemoryWithRefresh` is an opt-in alternative to `InMemory`; existing cache functions are unchanged.
It loads on the first read and starts a background refresh on the first read after the TTL, serving
the last successful value while a refresh is in progress or after it fails. Cold reads wait for a
refresh unless the cold-cache retry delay applies. `WithForceRefresh()` always waits for a refresh.
Waiting reads receive the refresh error. Overlapping refreshes on the same cache share one fetch.
A forced read joins any fetch already in progress, even if it started before a recent write.

```go
getTeams := cache.InMemoryWithRefresh(30*time.Minute, fetchTeams)

teams, err := getTeams(requestCtx)
if err != nil {
    return err
}
// To wait for fresh data:
teams, err = getTeams(requestCtx, cache.WithForceRefresh())
if err != nil {
    return err
}
```

Each fetch retains the initiating read's context values, but not its cancellation or deadline.
Fetch functions should set their own timeout if needed; panics are not recovered. Failed refreshes
retry on the next read after one minute. Forced reads bypass this delay.

Normal reads return the last refresh error with the cached value until a refresh succeeds.
Do not share a cache between callers if the fetched value depends on caller-specific context.
`WithRefreshTTL()` postpones expiration of a fresh value, including a pending retry. Use
`persist.Forever` to disable expiration. Cached values must not be mutated by callers.
