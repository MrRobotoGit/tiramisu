// Package apidocs is the reference of the stable HTTP API on :9080, served as a page at /api-docs.
// The registry is the contract: tests check every path and MCP tool against the handlers.
package apidocs

// Param is one request field or query parameter.
type Param struct {
	Name, Type string
	Required   bool
	Desc       string
}

// Status is one response code worth knowing.
type Status struct {
	Code int
	Desc string
}

// Endpoint is one documented route. Example and Response are shown verbatim; Example may
// use {{ORIGIN}} for the address the browser is on.
type Endpoint struct {
	Method, Path, Summary string
	Desc                  string
	ParamsIn              string // "query" or "body"
	Params                []Param
	Example               string
	Response              string
	OK                    int
	Errors                []Status
}

// Group is a section of the page.
type Group struct {
	ID, Name, Desc string
	Endpoints      []Endpoint
}

// Common are the answers any endpoint can give, shown once above the groups.
var Common = []Status{
	{401, `sign-in on and no valid token: {"error":"unauthorized"}`},
	{403, "a token of the wrong type: MCP tokens open /mcp only, player tokens /api/player/v1 and POST /api/library/remove only, API tokens everything else but /mcp and /api/auth"},
	{302, "same, for a browser asking for a page: redirect to /login"},
	{403, "a write sent by a browser from another site, sign-in on or off. Behind a plain-HTTP proxy that rewrites Host, list it in auth_trusted_proxies and have it send X-Forwarded-Host"},
	{503, "sign-in state unreadable: run tiramisu --reset-auth"},
}

// MCPTools are the tools /mcp registers, in the order the page lists them.
var MCPTools = []string{
	"resolve_title", "search_releases", "get_job", "cancel_job", "add_release",
	"resolve_album", "search_album", "add_album", "split_album_pack", "inspect_torrent", "add_audio",
	"list_library", "list_gaps", "remove_entries", "check_consistency",
	"find_missing_episodes", "replace_show_releases", "remove_show",
}

// Groups is the stable public API. UI-only routes stay out on purpose.
var Groups = []Group{
	{ID: "library", Name: "Library", Desc: `Add, list and remove titles without touching the filesystem. Errors are {"error":"…"}; bodies up to 1 MiB.`, Endpoints: []Endpoint{
		{
			Method: "POST", Path: "/api/library/add", Summary: "Register a release and write its virtual .mkv",
			Desc: "Does what the sync does for one release: registers the torrent, waits for its file list, writes the " +
				"stub with the usual naming and asks the media server to rescan. A failed call removes the torrent it added, " +
				"and so does a client that hangs up during the wait: keep its timeout above metadata_wait. " +
				"For movie and tv, path is the stub on disk and fuse_path the same file under the FUSE mount. " +
				"For music and audiobook (list the files with inspect first), path is relative to the section, there is no " +
				"fuse_path, each file carries state created or present, and unknown fields are refused.",
			ParamsIn: "body",
			Params: []Param{
				{"type", "string", false, "movie (default) or tv; music or audiobook, lowercase exactly"},
				{"hash", "string", false, "Info hash (40 hex or 32 base32). hash or magnet is required"},
				{"magnet", "string", false, "Magnet link; for video its hash wins over hash"},
				{"title", "string", true, "Title as the media server should show it"},
				{"release_title", "string", false, "Movies: raw release name, quality tags (DV, Atmos, REMUX) are read from it. Defaults to title"},
				{"year", "int", false, "Movies: release year"},
				{"release_date", "string", false, "Movies: release date; wins over year"},
				{"imdb", "string", false, "Movies: written into the stub"},
				{"season", "int", false, "TV: required"},
				{"episode", "int", false, "TV: leave it out for a season pack, which files every file named SxxEyy (seasons taken from the names, specials of season 0 in Season.00) and always answers 201"},
				{"season_episode_count", "int", false, "TV: episode count of season. Caps season-less anime numbers so Show - 25 requested as season 2 is refused instead of filed as S02E25; explicit SxxEyy tags are not capped"},
				{"season_episode_counts", "object", false, "TV: map of season number to episode count, for packs across several seasons. season_episode_count covers the requested season when this is omitted"},
				{"first_air_date", "string", false, "TV: puts the year in the series folder"},
				{"quality_score", "int", false, "TV: what the next sync compares against before replacing"},
				{"is_4k", "bool", false, "Movies: overrides the resolution read from release_title"},
				{"file_index", "int", false, "1-based file inside the torrent. Absent: the largest video, or for an episode the file named SxxEyy. Not on a season pack"},
				{"torrent_file", "base64", false, "The release's .torrent: metadata at once, with its own trackers. Must be the same release as hash; above ~750 KB it no longer fits the 1 MiB body"},
				{"metadata_wait", "int", false, "Seconds to wait for the swarm (default 60, max 300)"},
				{"files", "array", false, "Music and audiobook: required, 1-512 of {source_path, path[, cue_track, tags, external_id, external_id_ns]}. source_path comes from inspect; path is relative to the section and ends in _<last 8 hex of the hash> plus the source's extension (music .flac; audiobook .m4b, .m4a, .mp3)"},
			},
			Example: "curl -X POST --max-time 120 \\\n" +
				"  -H 'Authorization: Bearer tmr_…' \\\n" +
				"  -H 'Content-Type: application/json' \\\n" +
				"  -d '{\"type\":\"movie\",\"hash\":\"<infohash>\",\"title\":\"Dummy Bunny\",\"year\":2024,\n" +
				"       \"release_title\":\"Dummy.Bunny.2024.2160p.UHD.BluRay.REMUX.DV.Atmos-GRP\"}' \\\n" +
				"  {{ORIGIN}}/api/library/add",
			Response: "{\n  \"hash\": \"0a1b…e7f8a9b0\",\n  \"title\": \"Dummy Bunny\",\n  \"type\": \"movie\",\n  \"files\": [{\n" +
				"    \"path\": \"/…/movies/Dummy_Bunny_2024_2160p_DV_Atmos_REMUX_e7f8a9b0.mkv\",\n" +
				"    \"fuse_path\": \"movies/Dummy_Bunny_2024_2160p_DV_Atmos_REMUX_e7f8a9b0.mkv\",\n    \"size\": 61203886080,\n    \"file_index\": 1\n  }],\n" +
				"  \"already_present\": false\n}",
			OK: 201,
			Errors: []Status{{200, "already present"}, {400, "bad request, body over 1 MiB, unknown field (audio)"}, {405, "not POST"},
				{409, `audio: path or source already taken; on a library slave, movie and tv: {"error":"library_from_master","master":"<name>","message":"<the text>"}`}, {422, "no video, episode or source file to use"},
				{500, "stub or registry write failed"}, {502, "engine refused the torrent"},
				{503, "state DB, media directory, audio registry or cue sheet unavailable"}, {504, "no metadata in time, or the client hung up"}},
		},
		{
			Method: "GET", Path: "/api/library/list", Summary: "What the library holds: movie, tv, gaps or audio",
			Desc: "One entry per stub. movie and tv answer an array (hash is the full lowercase hex). gaps answers the episodes " +
				"the reaper removed, oldest first, at most 500 with the total in the X-Total-Count header. music and audiobook " +
				"answer {items, next_cursor}: next_cursor is \"\" on the last page, otherwise pass it back as cursor. " +
				"Any other type, including series, show or Music, falls back to the movie list.",
			ParamsIn: "query",
			Params: []Param{
				{"type", "string", false, "movie (default), tv, gaps, music or audiobook"},
				{"prefix", "string", false, "Audio: only paths starting with this string; end it with / for one folder, e.g. Artist/"},
				{"limit", "int", false, "Audio: page size (default 200, max 1000)"},
				{"cursor", "string", false, "Audio: next_cursor of the previous page"},
				{"failures", "1", false, "Audio: add the reachability counters (only the value 1)"},
			},
			Example:  "curl -H 'Authorization: Bearer tmr_…' \\\n  '{{ORIGIN}}/api/library/list?type=tv'",
			Response: "[\n  {\n    \"path\": \"/…/tv/Dummy_Bunny (2015)/Season.01/Dummy_Bunny_S01E02_0a1b2c3d.mkv\",\n    \"fuse_path\": \"tv/Dummy_Bunny (2015)/Season.01/Dummy_Bunny_S01E02_0a1b2c3d.mkv\",\n    \"size\": 2147483648,\n    \"hash\": \"0a1b2c3d…\",\n    \"file_index\": 1,\n    \"season\": 1,\n    \"episode\": 2\n  }\n]",
			OK:       200,
			Errors:   []Status{{405, "not GET"}, {500, "a media directory or the gaps could not be read"}, {503, "audio registry unavailable"}},
		},
		{
			Method: "GET", Path: "/api/library/diagnostics", Summary: "Read-only consistency check of the library against the engine",
			Desc: "Compares the torrents Tentacle holds with what the library references (stubs under movies/ and tv/, tv_episodes, audio " +
				"projections) and with the inode map. Each check has a count and up to 20 samples: orphan_torrents (with " +
				"older_than_30_days), missing_torrents, stubs_without_hash, tv_stubs_unregistered, tv_registry_without_stub, " +
				"inode_ghosts, stale_metadata_failures, stuck_audio. It changes nothing; one run at a time. Torrents added in " +
				"the last 10 minutes are not counted as orphans; while a sync runs the counts can be off by what it is changing. " +
				"With cached=1 it returns the last result since startup (null before the first) without walking anything.",
			Params:   []Param{{"cached", "1", false, "Return the last result instead of running the check"}},
			ParamsIn: "query",
			Example:  "curl -H 'Authorization: Bearer tmr_…' {{ORIGIN}}/api/library/diagnostics",
			Response: "{\n  \"at\": 1795600000,\n  \"duration_ms\": 900,\n  \"checks\": [\n    {\"id\": \"orphan_torrents\", \"description\": \"…\", \"count\": 598, \"older_than_30_days\": 594, \"samples\": [\"0a1b… Some.Release (2026-09-23)\"]}\n  ]\n}",
			OK:       200,
			Errors:   []Status{{405, "not GET"}, {409, "a check is already running"}, {500, "the state DB or a media directory could not be read"}},
		},
		{
			Method: "POST", Path: "/api/library/orphans", Summary: "List or remove the torrents nothing references",
			Desc: "The orphan torrents of the consistency check, older than min_age_days, oldest first. dry_run defaults to " +
				"true and only lists them; with dry_run false each one is removed from the engine after a last check that no " +
				"stub, tv_episodes row, audio projection or add in flight cites it (kept otherwise). At most max per call. " +
				"Refused while a stub cannot be read, since its torrent cannot be told. One run at a time, shared with the check.",
			Params: []Param{
				{"dry_run", "bool", false, "true (default) lists only"},
				{"max", "int", false, "Torrents per call, default 50, at most 1000"},
				{"min_age_days", "int", false, "Only torrents added before this many days ago, default 7"},
				{"counters_only", "bool", false, "With dry_run false: clear the stale failure counters, remove no torrent"},
			},
			ParamsIn: "body",
			Example:  "curl -X POST -H 'Authorization: Bearer tmr_…' -d '{\"dry_run\":true}' {{ORIGIN}}/api/library/orphans",
			Response: "{\n  \"dry_run\": true,\n  \"candidates\": 598,\n  \"selected\": [{\"hash\": \"0a1b…\", \"title\": \"Some.Release\", \"added\": \"2026-04-04\"}],\n  \"released\": [], \"kept\": [], \"failed\": [],\n  \"duration_ms\": 1100\n}",
			OK:       200,
			Errors:   []Status{{400, "malformed body"}, {405, "not POST"}, {409, "a check or collection is running, or a stub cannot be read"}, {500, "the state DB or a media directory could not be read"}},
		},
		{
			Method: "POST", Path: "/api/library/release", Summary: "Remove a torrent from the engine if nothing references it",
			Desc: "For a client that hydrated a torrent (inspect) and filed nothing from it. The torrent goes only if no stub, " +
				"tv_episodes row, audio projection or add in flight cites it; released says whether it went.",
			Params:   []Param{{"hash", "string", true, "40-character info hash"}},
			ParamsIn: "body",
			Example:  "curl -X POST -H 'Authorization: Bearer tmr_…' -d '{\"hash\":\"0a1b…\"}' {{ORIGIN}}/api/library/release",
			Response: "{\"released\": true}",
			OK:       200,
			Errors:   []Status{{400, "malformed body or hash"}, {404, "the engine does not hold this torrent"}, {405, "not POST"}, {502, "the engine or a reference check failed"}},
		},
		{
			Method: "POST", Path: "/api/library/remove", Summary: "Remove a stub, optionally blacklisting the release",
			Desc: "The torrent goes only when no other stub points at it: a season pack is one torrent behind many episodes. " +
				"Without blacklist the sync may add the title back, which is what you want when replacing a release. " +
				"warnings appears only when something went half-way, e.g. the stub went but the blacklist was not written; " +
				"torrent_errors when the stub went but the engine kept the torrent (the orphan collection takes it later). " +
				"Audio is idempotent and answers other objects: by path {type, path, removed (bool), state \"absent\" when " +
				"nothing was there, torrent_referenced, torrent_dropped}; by prefix {type, prefix, removed (count), " +
				"torrent_referenced, torrent_dropped}.",
			ParamsIn: "body",
			Params: []Param{
				{"path", "string", false, "Stub path as list returns it (absolute, relative or fuse_path). One of path, hash or prefix is required"},
				{"hash", "string", false, "Video: every stub of this torrent (40 hex)"},
				{"prefix", "string", false, "Audio: a whole album by folder; not together with path"},
				{"type", "string", false, "music or audiobook, exactly; anything else is treated as video"},
				{"blacklist", "bool", false, "Video: keep the release out of future syncs (audio answers 400)"},
				{"drop_torrent", "bool", false, "Audio: also remove the torrent once nothing uses it"},
			},
			Example: "curl -X POST -H 'Authorization: Bearer tmr_…' \\\n" +
				"  -H 'Content-Type: application/json' \\\n" +
				"  -d '{\"path\":\"movies/Dummy_Bunny_2024_2160p_DV_Atmos_REMUX_e7f8a9b0.mkv\",\"blacklist\":true}' \\\n" +
				"  {{ORIGIN}}/api/library/remove",
			Response: "{\n  \"removed\": [\"/…/movies/Dummy_Bunny_2024_2160p_DV_Atmos_REMUX_e7f8a9b0.mkv\"]\n}",
			OK:       200,
			Errors: []Status{{400, "bad request"}, {404, "video: no stub at that path or with that hash"}, {405, "not POST"},
				{409, `audio: the file on disk is not the expected stub, or the prefix spans several torrents; on a library slave, every video removal: {"error":"library_from_master","master":"<name>","message":"<the text>"}`},
				{500, "a stub could not be deleted"}, {503, "audio registry unavailable"}},
		},
		{
			Method: "POST", Path: "/api/library/inspect", Summary: "Hydrate a torrent and list its files (music, audiobooks)",
			Desc: "Step one for audio: the engine adds the torrent and returns its files, and the tracks of any cue sheet, so the " +
				"caller can name each file in add. The torrent stays in the engine afterwards: add it, or remove it, to settle it.",
			ParamsIn: "body",
			Params: []Param{
				{"hash", "string", false, "Info hash. hash or magnet is required; if both, they must agree"},
				{"magnet", "string", false, "Magnet link"},
				{"title", "string", true, "Shown in the engine while it resolves"},
				{"torrent_file", "base64", false, "The release's .torrent, as for add"},
				{"metadata_wait", "int", false, "Seconds to wait for the swarm (default 60, max 300)"},
			},
			Example: "curl -X POST --max-time 120 -H 'Authorization: Bearer tmr_…' \\\n" +
				"  -H 'Content-Type: application/json' \\\n" +
				"  -d '{\"magnet\":\"magnet:?xt=urn:btih:…\",\"title\":\"Dummy Bunny - Album\"}' \\\n  {{ORIGIN}}/api/library/inspect",
			Response: "{\n  \"hash\": \"5c6d…\",\n  \"files\": [\n    {\"source_path\": \"Album/01 - Intro.flac\", \"file_index\": 1, \"size\": 31457280}\n  ],\n  \"cue_tracks\": [\n    {\"source_path\": \"Album/Album.flac\", \"track\": 1, \"title\": \"Intro\", \"performer\": \"Dummy Bunny\"}\n  ]\n}",
			OK:       200,
			Errors: []Status{{400, "bad request, hash and magnet disagree, torrent_file of another release"}, {405, "not POST"},
				{408, "request cancelled"}, {502, "engine refused the torrent"}, {504, "no metadata in time"}},
		},
	}},
	{ID: "search", Name: "Search and add", Desc: `Find a title, search its releases the way the sync does and add the one you choose: the same steps as the MCP tools of the same name, over REST. Searches and adds run as jobs (shared with /mcp): start one, then poll GET /api/library/jobs/{id}. A job is kept 30 minutes after it ends; at most 20 run at once. Errors are {"error":"…"}.`, Endpoints: []Endpoint{
		{
			Method: "POST", Path: "/api/library/resolve-title", Summary: "Find a film or a show on TMDB",
			Desc:     "Up to 5 matches with the IMDb id the search needs, the TMDB id (shows) and the poster path (an image.tmdb.org path) and TMDB's plot summary. MCP: resolve_title.",
			ParamsIn: "body",
			Params: []Param{
				{"query", "string", true, "Title to look up"},
				{"type", "string", true, "movie or tv"},
				{"year", "int", false, "Release or first-air year, narrows the match"},
			},
			Example:  "curl -X POST -H 'Authorization: Bearer tmr_…' -H 'Content-Type: application/json' \\\n  -d '{\"query\":\"Dune\",\"type\":\"movie\",\"year\":1984}' {{ORIGIN}}/api/library/resolve-title",
			Response: "{\n  \"results\": [\n    {\"title\": \"Dune\", \"year\": 1984, \"imdb\": \"tt0087182\", \"tmdb_id\": 841, \"poster\": \"/b1b3x9ab.jpg\", \"overview\": \"In the year 10,191…\"}\n  ]\n}",
			OK:       200,
			Errors:   []Status{{400, "missing query, type not movie or tv"}, {502, "TMDB unreachable"}},
		},
		{
			Method: "POST", Path: "/api/library/search", Summary: "Search the releases of a film or a show",
			Desc: "Starts a job that searches Prowlarr and Torrentio with the deployment's Release Selection profile, the same gates and score as the sync. " +
				"The job's search holds the candidates, best score first; complete=false means an indexer failed or timed out. MCP: search_releases.",
			ParamsIn: "body",
			Params: []Param{
				{"type", "string", true, "movie or tv"},
				{"imdb", "string", true, "IMDb id from resolve-title"},
				{"title", "string", false, "movie: required, from resolve-title; it names the file"},
				{"year", "int", false, "movie: required, from resolve-title"},
				{"tmdb_id", "int", false, "tv: required"},
				{"seasons", "int[]", false, "tv: seasons to search; default the last two"},
				{"overrides", "object", false, "Partial {movies, tv, language} profile for this search only"},
			},
			Example:  "curl -X POST -H 'Authorization: Bearer tmr_…' -H 'Content-Type: application/json' \\\n  -d '{\"type\":\"movie\",\"imdb\":\"tt0087182\",\"title\":\"Dune\",\"year\":1984}' {{ORIGIN}}/api/library/search",
			Response: "{\"job_id\": \"3d1adec27a9bed24\"}",
			OK:       202,
			Errors:   []Status{{400, "a required field is missing"}, {503, "20 jobs already running"}},
		},
		{
			Method: "GET", Path: "/api/library/jobs/{id}", Summary: "Read a search or an add",
			Desc: "status is running, done or failed. A search fills search (films and shows) or album; an add fills add or album_added. " +
				"wait holds the answer up to that many seconds (max 25) while the job runs. MCP: get_job.",
			ParamsIn: "query",
			Params:   []Param{{"wait", "int", false, "Seconds to wait for the job to end, max 25"}},
			Example:  "curl -H 'Authorization: Bearer tmr_…' '{{ORIGIN}}/api/library/jobs/3d1adec27a9bed24?wait=20'",
			Response: "{\n  \"job_id\": \"3d1adec27a9bed24\",\n  \"kind\": \"search\",\n  \"status\": \"done\",\n  \"search\": {\n    \"type\": \"movie\",\n    \"complete\": true,\n    \"had_raw\": true,\n    \"candidates\": [\n      {\"hash\": \"5c6d…\", \"name\": \"Dune.1984.2160p.UHD.BluRay.REMUX.DV.HDR\", \"size_gb\": 78.3, \"seeders\": 41, \"is_4k\": true, \"score\": 1660}\n    ]\n  }\n}",
			OK:       200,
			Errors:   []Status{{404, "unknown job: it expired or tiramisu restarted"}},
		},
		{
			Method: "POST", Path: "/api/library/jobs/{id}/cancel", Summary: "Stop a running search",
			Desc:     "Frees the job's slot. Adds cannot be cancelled. MCP: cancel_job.",
			Example:  "curl -X POST -H 'Authorization: Bearer tmr_…' {{ORIGIN}}/api/library/jobs/3d1adec27a9bed24/cancel",
			Response: "{\"job_id\": \"3d1adec27a9bed24\", \"cancelled\": true}",
			OK:       200,
			Errors:   []Status{{404, "unknown job"}, {409, "the job already ended, or it is an add"}},
		},
		{
			Method: "POST", Path: "/api/library/add-release", Summary: "Add the release chosen from a search",
			Desc: "Files the candidate as the sync would: title, year, quality tags and score come from the search; a TV release is checked against the show's names. " +
				"Starts a job; its add holds the files written. Refused on a node whose library comes from a friend. MCP: add_release (its explicit mode, for a release named outside a search, works here too).",
			ParamsIn: "body",
			Params: []Param{
				{"job_id", "string", true, "The search the release came from"},
				{"hash", "string", true, "The chosen candidate's hash"},
				{"season", "int", false, "tv: overrides the candidate's season"},
				{"episode", "int", false, "tv: overrides the candidate's episode"},
			},
			Example:  "curl -X POST -H 'Authorization: Bearer tmr_…' -H 'Content-Type: application/json' \\\n  -d '{\"job_id\":\"3d1adec27a9bed24\",\"hash\":\"5c6d…\"}' {{ORIGIN}}/api/library/add-release",
			Response: "{\"job_id\": \"9f20c4be11d07a35\"}",
			OK:       202,
			Errors:   []Status{{400, "the search is still running or failed, the hash is not one of its candidates"}, {409, "the library comes from a friend"}, {503, "20 jobs already running"}},
		},
		{
			Method: "POST", Path: "/api/library/resolve-album", Summary: "Find an album on Deezer or MusicBrainz",
			Desc: "With query, a free-text search on Deezer, or on MusicBrainz when Deezer fails (up to 40): the discography of the artist it names first (album types from Music discovery, newest first), then the albums matching the text; a Deezer result carries deezer_id and no rg_id. With artist alone, the discography (album types from Music discovery) from MusicBrainz, or from Deezer when MusicBrainz is busy or does not know the artist; with artist and album, that album. " +
				"present=true means it is already in the library. MCP: resolve_album.",
			ParamsIn: "body",
			Params: []Param{
				{"query", "string", false, "Free text; or artist"},
				{"artist", "string", false, "Required without query"},
				{"album", "string", false, "Omit to list the discography"},
			},
			Example:  "curl -X POST -H 'Authorization: Bearer tmr_…' -H 'Content-Type: application/json' \\\n  -d '{\"query\":\"dune part two\"}' {{ORIGIN}}/api/library/resolve-album",
			Response: "{\n  \"albums\": [\n    {\"rg_id\": \"8a5d…\", \"title\": \"Dune: Part Two (Original Motion Picture Soundtrack)\", \"artist\": \"Hans Zimmer\", \"year\": 2024, \"type\": \"Soundtrack\", \"present\": false}\n  ]\n}",
			OK:       200,
			Errors:   []Status{{400, "neither query nor artist"}, {502, "MusicBrainz unreachable"}},
		},
		{
			Method: "POST", Path: "/api/library/search-album", Summary: "Search the releases of an album",
			Desc: "Starts a job with the music sync's own search: Prowlarr, lossless only (FLAC), seeder floor and size cap from Music discovery. " +
				"The job's album holds the candidates; a warning means rg_id may name another album, and an rg_id MusicBrainz does not know fails the job. Without rg_id, if MusicBrainz is busy the candidates still come with a warning and add-album identifies the album. A candidate with no_peers sent no metadata to an add in the last hours and is listed last. MCP: search_album.",
			ParamsIn: "body",
			Params: []Param{
				{"artist", "string", true, "From resolve-album"},
				{"album", "string", true, "From resolve-album"},
				{"rg_id", "string", false, "MusicBrainz release group, from resolve-album; omitted for a Deezer result, then looked up on MusicBrainz by artist and album"},
			},
			Example:  "curl -X POST -H 'Authorization: Bearer tmr_…' -H 'Content-Type: application/json' \\\n  -d '{\"artist\":\"Hans Zimmer\",\"album\":\"Dune: Part Two\",\"rg_id\":\"8a5d…\"}' {{ORIGIN}}/api/library/search-album",
			Response: "{\"job_id\": \"71c0e5d2a4b9f318\"}",
			OK:       202,
			Errors:   []Status{{400, "a required field is missing"}, {503, "20 jobs already running"}},
		},
		{
			Method: "POST", Path: "/api/library/add-album", Summary: "Add the album release chosen from a search",
			Desc:     "Files it as the music sync would: MusicBrainz track ids, library naming, cue images split per track. If the chosen release's swarm sends no metadata in a minute, the next candidates are tried in turn (up to two). Starts a job; its album_added lists the files, the release filed (hash, name) and the ones skipped. MCP: add_album.",
			ParamsIn: "body",
			Params: []Param{
				{"job_id", "string", true, "The search-album job"},
				{"hash", "string", true, "The chosen candidate"},
			},
			Example:  "curl -X POST -H 'Authorization: Bearer tmr_…' -H 'Content-Type: application/json' \\\n  -d '{\"job_id\":\"71c0e5d2a4b9f318\",\"hash\":\"e1f2…\"}' {{ORIGIN}}/api/library/add-album",
			Response: "{\"job_id\": \"0b7d93e1c2a4f566\"}",
			OK:       202,
			Errors:   []Status{{400, "the search is still running or failed, the hash is not one of its candidates"}, {503, "20 jobs already running"}},
		},
		{
			Method: "POST", Path: "/api/library/split-pack", Summary: "Refile a discography filed as one album",
			Desc: "For a torrent of several albums, one folder each, that was filed under a single album: each album goes to its own folder with its MusicBrainz release group and track ids (an album MusicBrainz does not know keeps its folder name and no ids). " +
				"Only the albums the library already holds part of are moved, the rest of the discography stays out. The torrent's tracks are removed and filed again; an album whose add fails is put back at its old paths. Starts a job; its pack lists the albums. MCP: split_album_pack.",
			ParamsIn: "body",
			Params: []Param{
				{"hash", "string", true, "The torrent, as the add-album conflict names it"},
			},
			Example:  "curl -X POST -H 'Authorization: Bearer tmr_…' -H 'Content-Type: application/json' \\\n  -d '{\"hash\":\"72eebd73a8c6ea38da6f4c25f4a657477cf98fe9\"}' {{ORIGIN}}/api/library/split-pack",
			Response: "{\"job_id\": \"5a1c0e9d7b3f2468\"}",
			OK:       202,
			Errors:   []Status{{400, "hash is not a 40-character info hash"}, {503, "20 jobs already running"}},
		},
		{
			Method: "POST", Path: "/api/library/series/{action}", Summary: "Find missing episodes, replace or remove a show",
			Desc: "action is find, replace or remove; key is the show's folder under tv/ (as list prints it in fuse_path). " +
				"find searches now, with the TV sync's own rules, only the seasons with episodes missing between those on disk, or already aired after the last one. " +
				"replace blacklists the show's releases by hash (the show stays wanted) and searches every season again; an episode is swapped only when a new release lands. " +
				"remove removes every episode and blacklists the releases and the show. started=false: the search waits for the TV sync in progress. " +
				"replace and remove are refused on a node whose library comes from a friend. MCP: find_missing_episodes, replace_show_releases, remove_show.",
			ParamsIn: "body",
			Params:   []Param{{"key", "string", true, "The show's folder, e.g. Tires (2024)"}},
			Example:  "curl -X POST -H 'Authorization: Bearer tmr_…' -H 'Content-Type: application/json' \\\n  -d '{\"key\":\"Tires (2024)\"}' {{ORIGIN}}/api/library/series/find",
			Response: "{\"name\": \"Tires\", \"seasons\": [2], \"started\": true}",
			OK:       200,
			Errors:   []Status{{400, "no key"}, {404, "no such show, or an action other than find, replace, remove"}, {409, "nothing missing, the TV sync is unavailable or held by a friend, the library comes from a friend"}},
		},
	}},
	{ID: "scheduler", Name: "Scheduler", Desc: "Run the sync jobs on demand and read their state. Error bodies are plain text.", Endpoints: []Endpoint{
		{
			Method: "GET", Path: "/api/scheduler/status", Summary: "Last and next run of every job",
			Desc: "One entry per job (movies, tv, music, watchlist). last_run is when the job last finished, in the server's time " +
				"zone; a job that never ran shows 0001-01-01T00:00:00Z. next_run follows the job's schedule and is meaningful " +
				"only with the scheduler enabled. last_status is ok, failed, stopped or held (stopped, or not started, because a library master is active; absent before the first run); " +
				"last_error appears after a failure. held_by names the friend whose library this node gets: movies, tv and " +
				"watchlist do not run meanwhile (the saved schedule is kept); absent otherwise.",
			Example: "curl -H 'Authorization: Bearer tmr_…' {{ORIGIN}}/api/scheduler/status",
			Errors:  []Status{{405, "not GET"}},
			Response: "{\n  \"movies\": {\n    \"last_run\": \"2026-11-17T03:41:12.483920117+01:00\",\n    \"next_run\": \"2026-11-18T03:00:00+01:00\",\n    \"running\": false,\n    \"last_status\": \"ok\"\n  },\n" +
				"  \"music\": {\n    \"last_run\": \"2026-11-16T04:02:09.1+01:00\",\n    \"next_run\": \"0001-01-01T00:00:00Z\",\n    \"running\": false,\n    \"last_error\": \"plex reports no music library\",\n    \"last_status\": \"failed\"\n  },\n  \"tv\": { … },\n  \"watchlist\": { … }\n}",
			OK: 200,
		},
		{
			Method: "POST", Path: "/api/scheduler/{job}/run", Summary: "Start a job now: movies, tv, watchlist or music",
			Desc: "Answers at once; the job runs in the background, follow it with status. A manual run ignores the schedule " +
				"switches: a job disabled in the configuration still runs.",
			Example: "curl -X POST -H 'Authorization: Bearer tmr_…' {{ORIGIN}}/api/scheduler/movies/run",
			OK:      202,
			Errors: []Status{{404, "not /run or /stop"}, {405, "not POST"}, {409, "unknown job, or already running; on a library slave, movies, tv and watchlist answer " +
				`{"error":"library_from_master","master":"marco-nas","message":"Movies, TV and Watchlist syncs are off while marco-nas sends you its library. Your schedule is kept and comes back when you leave."}`}},
		},
		{
			Method: "POST", Path: "/api/scheduler/{job}/stop", Summary: "Ask a running job to stop",
			Desc:    "Answers at once; running stays true until the job notices, then last_status becomes stopped.",
			Example: "curl -X POST -H 'Authorization: Bearer tmr_…' {{ORIGIN}}/api/scheduler/movies/stop",
			OK:      202,
			Errors:  []Status{{404, "not /run or /stop"}, {405, "not POST"}, {409, "not running (also for an unknown job)"}},
		},
	}},
	{ID: "status", Name: "Status & metrics", Desc: "Read-only: what the engine is doing.", Endpoints: []Endpoint{
		{
			Method: "GET", Path: "/api/health", Summary: "Tentacle, FUSE, VPN, media servers and system load",
			Desc: "A snapshot refreshed every 2.5 s, always 200: a down service shows ok false. Right after start every field is " +
				"empty until the first refresh. media_servers is null when none is configured; cache_hit_rate_pct is null " +
				"unless something is streaming. download_mbps and upload_mbps are megabits per second.",
			Example: "curl -H 'Authorization: Bearer tmr_…' {{ORIGIN}}/api/health",
			Response: "{\n  \"timestamp\": \"2026-11-17T20:01:05.12+01:00\",\n  \"uptime\": \"3h12m5s\",\n  \"cpu_pct\": 14.2,\n  \"ram_pct\": 48.1,\n" +
				"  \"tentacle\": {\"ok\": true, \"latency_ms\": 2},\n  \"fuse\": {\"ok\": true, \"latency_ms\": 0},\n  \"vpn\": {\"ok\": true, \"latency_ms\": 0},\n" +
				"  \"natpmp\": {\"ok\": true, \"latency_ms\": 0},\n  \"media_servers\": [{\"product\": \"Plex\", \"ok\": true, \"latency_ms\": 12}],\n" +
				"  \"total_torrents\": 3,\n  \"active_count\": 1,\n  \"download_mbps\": 38.4,\n  \"upload_mbps\": 1.2,\n  \"cache_hit_rate_pct\": null,\n  …\n}",
			OK: 200,
		},
		{
			Method: "GET", Path: "/api/torrents", Summary: "Torrents in memory with speed and peers",
			Desc: "Refreshed every 2.5 s. status is idle, downloading (above 0.01 MiB/s) or streaming (active but not " +
				"downloading); speed_mbs and up_mbs are MiB/s; each entry of peer_rates carries kbps (download) and up_kbps (upload) in KiB/s, and friend (the friend's name) on a proven friend link, with friend_role helping_you or you_help while a help runs on that torrent. title is the engine's name; clean_title is filled only while a media " +
				"server plays it. cache_filled and cache_capacity are the bytes the piece cache in RAM holds for the torrent and its size. An unreachable engine answers [].",
			Example: "curl -H 'Authorization: Bearer tmr_…' {{ORIGIN}}/api/torrents",
			Response: "[\n  {\n    \"hash\": \"e7f8…\",\n    \"title\": \"Dummy.Bunny.2024.2160p.DV.mkv\",\n    \"clean_title\": \"\",\n    \"speed_mbs\": 4.8,\n    \"up_mbs\": 0.15,\n    \"peers\": 31,\n    \"seeders\": 22,\n" +
				"    \"size\": 61203886080,\n    \"bytes_read\": 1073741824,\n    \"is_priority\": true,\n    \"status\": \"downloading\",\n    \"is_4k\": true,\n    \"is_dv\": true\n  }\n]",
			OK: 200,
		},
		{
			Method: "GET", Path: "/metrics", Summary: "Counters and gauges, one JSON object",
			Desc: "Stable fields: version, uptime (unrounded Go duration), latest_version (empty until the " +
				"first update check), update_available, config_source, read_ahead_*, shield_active, github_stars. The " +
				"other fields are diagnostic and may change between releases.",
			Example: "curl -H 'Authorization: Bearer tmr_…' {{ORIGIN}}/metrics | jq '{version, uptime, update_available}'",
			Response: "{\n  \"version\": \"v1.11.15\",\n  \"config_source\": \"/home/pi/Tiramisu/STATE/tiramisu.db#42\",\n  \"uptime\": \"3h12m5.183746291s\",\n" +
				"  \"latest_version\": \"v1.11.15\",\n  \"update_available\": false,\n  \"read_ahead_budget\": 268435456,\n  \"shield_active\": false,\n  \"github_stars\": 159,\n  …\n}",
			OK: 200,
		},
		{
			Method: "GET", Path: "/metrics/ttff", Summary: "Time to first frame, stalls and seek latency",
			Desc: "Cumulative since start. Each histogram is {avg, p50, p95, p99, max, count} in whole " +
				"milliseconds; percentiles are bucket bounds (1, 5, 10, 25, 50, 100, 250, 500, 1000, 3000, 10000 ms), all zero " +
				"without samples. Header, deep-read and stall figures are added when a session closes (60 s idle); seek and " +
				"read latency update live. A stall is a read over 1 s.",
			Example: "curl -H 'Authorization: Bearer tmr_…' {{ORIGIN}}/metrics/ttff",
			Response: "{\n  \"sessions_completed\": 42,\n  \"sessions_filtered\": 3,\n  \"open_to_header_ms\": {\"avg\": 412, \"p50\": 250, \"p95\": 1000, \"p99\": 3000, \"max\": 2870, \"count\": 42},\n" +
				"  \"open_to_deep_read_ms\": { … },\n  \"seek_latency_ms\": { … },\n  \"read_latency_ms\": {\"warmup_head\": { … }, \"warmup_tail\": { … }, \"racache_hit\": { … }, \"fetch_block\": { … }},\n" +
				"  \"stalls\": {\"count\": 2, \"max_ms\": 1400}\n}",
			OK: 200,
		},
	}},
	{ID: "config", Name: "Configuration", Desc: "The configuration and the Tentacle settings, stored in tiramisu.db as versions. Secrets are write-only. Error bodies are plain text.", Endpoints: []Endpoint{
		{
			Method: "GET", Path: "/api/config", Summary: "Current configuration, secrets left empty",
			Desc: "The values in effect, environment overrides included. The secrets (Plex token, TMDB and Prowlarr keys) come " +
				"back empty; secrets_configured says which are set.",
			Example: "curl -H 'Authorization: Bearer tmr_…' {{ORIGIN}}/api/config > config.json",
			OK:      200,
		},
		{
			Method: "POST", Path: "/api/config", Summary: "Change settings",
			Desc: "Send only the keys to change: the rest keeps its value, nested objects merge key by key, arrays are " +
				"replaced whole; null resets only arrays and optional objects. A scoring profile never saved starts from the " +
				"defaults. The whole object GET returns works too. An empty secret keeps the stored one. Each change is saved " +
				"as a new version; values set by environment variables are never saved, a key sent back with the env's value " +
				"keeps the saved one. A request that changes nothing adds no version. The blocklist, log_level and telemetry " +
				"apply at once; everything else is read at start-up (mount, syncers, clients) and needs POST /api/restart.",
			ParamsIn: "body",
			Example: "curl -X POST -H 'Authorization: Bearer tmr_…' \\\n" +
				"  -H 'Content-Type: application/json' \\\n  -d '{\"log_level\":\"DEBUG\"}' {{ORIGIN}}/api/config",
			Response: "(empty body)",
			OK:       200,
			Errors:   []Status{{400, "not a JSON object, a field of the wrong type, or over 1 MiB"}, {405, "not GET or POST"}, {403, "with sign-in on, an API token changed a key that only a signed-in session may change"}, {500, "the configuration could not be saved"}},
		},
		{
			Method: "GET", Path: "/api/config/history", Summary: "Configuration versions, newest first",
			Desc: "The last 50 saved versions, each with who saved it (source ui, api, internal, import, cli, rollback, " +
				"default; actor the user or the token name) and the keys it changed against the version before. The very first " +
				"version is compared to the defaults; once older versions are pruned the oldest kept one is a baseline " +
				"(baseline true, no changes). Secrets show as changed, never their values. restart says the version's changes " +
				"need POST /api/restart; it is not a restart pending. With sign-in on, only a signed-in Control Panel session: " +
				"tokens get 403.",
			ParamsIn: "query",
			Params:   []Param{{Name: "limit", Type: "int", Desc: "how many versions, 1-50 (default 50)"}},
			Example:  "curl {{ORIGIN}}/api/config/history?limit=5",
			Errors:   []Status{{403, "sign-in on and no Control Panel session"}},
			Response: "[\n  {\"id\": 42, \"created_at\": 1795530000, \"source\": \"ui\", \"actor\": \"admin\", \"note\": \"\",\n" +
				"   \"changes\": [{\"key\": \"log_level\", \"from\": \"\\\"INFO\\\"\", \"to\": \"\\\"DEBUG\\\"\"}],\n" +
				"   \"restart\": false, \"current\": true}\n]",
			OK: 200,
		},
		{
			Method: "GET", Path: "/api/config/history/{id}", Summary: "One saved version",
			Desc:    "The configuration as version id saved it, secrets left empty as in GET /api/config. Same access rule as the history.",
			Example: "curl {{ORIGIN}}/api/config/history/41",
			OK:      200,
			Errors:  []Status{{400, "id is not a number"}, {403, "sign-in on and no Control Panel session"}, {404, "no such version: the history keeps the last 50"}},
		},
		{
			Method: "GET", Path: "/api/config/history/{id}/restore", Summary: "What restoring a version would change",
			Desc: "The changes POST /api/config/rollback would make for id, without saving anything: the same answer, computed " +
				"against the configuration saved now. A key or token changed and later set back is no change. Same access rule as the history.",
			Example:  "curl {{ORIGIN}}/api/config/history/41/restore",
			Response: "{\"id\": 41, \"changed\": true, \"changes\": [{\"key\": \"metrics_port\", \"from\": \"9191\", \"to\": \"9080\"}], \"restart\": true}",
			OK:       200,
			Errors:   []Status{{400, "id is not a number"}, {403, "sign-in on and no Control Panel session"}, {404, "no such version"}},
		},
		{
			Method: "POST", Path: "/api/config/rollback", Summary: "Restore a saved version",
			Desc: "Saves version id again as the newest one (source rollback, note \"rollback to #id\"): nothing is deleted, so a " +
				"rollback can be rolled back. It keeps the install's telemetry id, and brings back the keys and tokens that version " +
				"had. It applies like POST /api/config; restart says whether POST /api/restart is needed. Unlike POST /api/config " +
				"it answers with the new version and what changed; changed is false when the version equals the one in use " +
				"(nothing is saved). Same access rule as the history.",
			ParamsIn: "body",
			Params:   []Param{{Name: "id", Type: "int", Required: true, Desc: "the version to restore"}},
			Example:  "curl -X POST -H 'Content-Type: application/json' -d '{\"id\":41}' {{ORIGIN}}/api/config/rollback",
			Response: "{\"id\": 43, \"changed\": true, \"changes\": [{\"key\": \"metrics_port\", \"from\": \"9191\", \"to\": \"9080\"}], \"restart\": true}",
			OK:       200,
			Errors:   []Status{{400, "the body is not {\"id\": N}"}, {403, "sign-in on and no Control Panel session"}, {404, "no such version"}, {500, "the configuration could not be saved"}},
		},
		{
			Method: "POST", Path: "/api/tentacle/settings", Summary: "Read, change or reset the Tentacle settings",
			Desc: "action get answers with the settings document in use (field names as keys, keys Tentacle does not interpret " +
				"included). action set saves sets: only the keys it names change, the others keep their values; unknown keys " +
				"are ignored and values out of range are clamped (ReaderReadAHead 5-100; ConnectionsLimit, CacheSize and " +
				"TorrentDisconnectTimeout at 0 or below take 25, 128 MiB and 30). action def puts the defaults back. set and def " +
				"answer 200 with an empty body and are recorded in the history unless nothing changed. TorrentDisconnectTimeout, " +
				"RetrackersMode, ResponsiveMode, AdaptiveShield, FriendsMaxHelps and ReaderReadAHead apply live; any other change reconnects the " +
				"BitTorrent client, so playback in progress stops. UseDisk and TorrentsSavePath take effect at the next start. " +
				"While NAT-PMP is on it owns PeersListenPort: set and def keep the forwarded port. Open to API tokens.",
			ParamsIn: "body",
			Params: []Param{{Name: "action", Type: "string", Required: true, Desc: "get, set or def"},
				{Name: "sets", Type: "object", Desc: "set only: the keys to change, e.g. {\"ConnectionsLimit\": 30}"}},
			Example: "curl -X POST -H 'Authorization: Bearer tmr_…' \\\n" +
				"  -H 'Content-Type: application/json' \\\n  -d '{\"action\":\"set\",\"sets\":{\"ConnectionsLimit\":30}}' {{ORIGIN}}/api/tentacle/settings",
			Response: "(get) {\"CacheSize\": 134217728, \"ReaderReadAHead\": 75, \"ConnectionsLimit\": 25, \"ResponsiveMode\": true, …}\n(set, def) empty body",
			OK:       200,
			Errors: []Status{{400, "bad JSON, sets missing or not an object, or an unknown action"}, {405, "not POST"},
				{500, "a value of the wrong type, or the settings could not be stored or applied (a failed apply stays saved and the next save retries it)"}},
		},
		{
			Method: "GET", Path: "/api/tentacle/history", Summary: "Tentacle settings versions, newest first",
			Desc: "The last 50 manual saves of the Tentacle settings (Control Panel, POST /api/tentacle/settings set or def, " +
				"a restore), each with source and actor and the keys it changed against the version before; kind is \"engine\". " +
				"Automatic changes are not versions: the NAT-PMP peer port, defaults written at start-up. StoreSettingsInJson, and " +
				"PeersListenPort while NAT-PMP is on, are never compared. The first entry is the settings when the history started " +
				"(note \"baseline\"). current says the settings in use match the newest version. Same access rule as the configuration history.",
			ParamsIn: "query",
			Params:   []Param{{Name: "limit", Type: "int", Desc: "how many versions, 1-50 (default 50)"}},
			Example:  "curl {{ORIGIN}}/api/tentacle/history?limit=5",
			Response: "[\n  {\"id\": 3, \"created_at\": 1795560000, \"source\": \"ui\", \"actor\": \"admin\", \"note\": \"\",\n" +
				"   \"changes\": [{\"key\": \"ConnectionsLimit\", \"from\": \"26\", \"to\": \"25\"}],\n" +
				"   \"restart\": false, \"current\": true, \"kind\": \"engine\"}\n]",
			OK:     200,
			Errors: []Status{{403, "sign-in on and no Control Panel session"}},
		},
		{
			Method: "GET", Path: "/api/tentacle/history/{id}/restore", Summary: "What restoring Tentacle settings would change",
			Desc:     "The changes POST /api/tentacle/rollback would make for id, against the settings in use, without applying anything.",
			Example:  "curl {{ORIGIN}}/api/tentacle/history/2/restore",
			Response: "{\"id\": 2, \"changed\": true, \"changes\": [{\"key\": \"ConnectionsLimit\", \"from\": \"25\", \"to\": \"26\"}], \"restart\": false}",
			OK:       200,
			Errors:   []Status{{400, "id is not a number"}, {403, "sign-in on and no Control Panel session"}, {404, "no such version"}},
		},
		{
			Method: "POST", Path: "/api/tentacle/rollback", Summary: "Restore saved Tentacle settings",
			Desc: "Puts version id in use like a Tentacle save: keys read on use (timeout, retrackers, responsive mode, shield, " +
				"read-ahead) apply live; any other change reconnects the BitTorrent client, so playback in progress stops. It is " +
				"recorded as a new version (source rollback, note \"rollback to #id\") unless it equals the settings in use. " +
				"changed is true only when a key the engine interprets changed. The peer port while NAT-PMP is on keeps its current value. restart is true when UseDisk or TorrentsSavePath changed: they take effect at the next start.",
			ParamsIn: "body",
			Params:   []Param{{Name: "id", Type: "int", Required: true, Desc: "the version to restore"}},
			Example:  "curl -X POST -H 'Content-Type: application/json' -d '{\"id\":2}' {{ORIGIN}}/api/tentacle/rollback",
			Response: "{\"changed\": true, \"changes\": [{\"key\": \"ConnectionsLimit\", \"from\": \"25\", \"to\": \"26\"}], \"restart\": false}",
			OK:       200,
			Errors:   []Status{{400, "the body is not {\"id\": N}"}, {403, "sign-in on and no Control Panel session"}, {404, "no such version"}, {500, "the settings could not be applied or recorded"}},
		},
		{
			Method: "POST", Path: "/api/restart", Summary: "Restart Tiramisu",
			Desc: "Answers, then shuts down gracefully and exits with code 75: systemd restarts it on any exit, the Docker " +
				"image on this code. Started by hand, it just exits.",
			Example:  "curl -X POST -H 'Authorization: Bearer tmr_…' {{ORIGIN}}/api/restart",
			Response: "{\"ok\": true}",
			OK:       200,
			Errors:   []Status{{405, "not POST"}},
		},
	}},
	{ID: "friends", Name: "Friends", Desc: "Pair with other Tiramisu nodes. Reading is open to API tokens; every action needs a Control Panel session when sign-in is on (tokens get 403). Errors are {\"error\":\"code\"}; 503 friends_disabled when the engine has no state DB.", Endpoints: []Endpoint{
		{
			Method: "GET", Path: "/api/friends", Summary: "This node, its friends, requests and open invites",
			Desc: "Never carries invite codes, pair keys or secrets. reach.state is reachable once an incoming handshake arrived since start, else checking. " +
				"Requests are pairing requests (in: they used our code, out: we used theirs); declared_name is what the other node says, not verified. " +
				"now is what a friend and this node exchange at this moment: links (proven peer links with their rates in KiB/s), helping_you (the friend helps our playback), " +
				"you_help (we help theirs; low_priority while one of our own playbacks is open) and not_helping (its last watch we refused: reason off, upload_off, cap, busy or unavailable). since is when the pairing was made. " +
				"online is true when the friend answered in the last maintenance period (about a minute) and false after two periods without an answer; it is absent until the first check after start, and checked is the unix time of that verdict. secure is true once the friend has spoken on the encrypted control channel: from then on plaintext with it is refused.",
			Example: "curl -H 'Authorization: Bearer tmr_…' {{ORIGIN}}/api/friends",
			Response: "{\n  \"self\": {\"name\": \"anna\", \"addr\": \"81.1.1.1:6881\", \"reach\": {\"state\": \"reachable\", \"last\": \"2026-11-22T10:00:00Z\", \"networks\": [\"tcp4\"]}},\n  \"friends\": [{\"name\": \"bruno\", \"state\": \"paired\", \"role\": \"inviter\", \"addr\": \"82.2.2.2:6881\", \"last_seen\": 1795600000, \"since\": 1795500000, \"online\": true, \"checked\": 1795600000,\n    \"now\": {\"links\": [{\"hash\": \"3f00…\", \"title\": \"Heat (1995)\", \"kbps\": 0, \"up_kbps\": 2150}], \"you_help\": [{\"hash\": \"3f00…\", \"title\": \"Heat (1995)\"}]}}],\n  \"requests\": [{\"id\": 3, \"direction\": \"in\", \"declared_name\": \"carla\", \"state\": \"pending\", \"expires\": 1795700000, \"created\": 1795600000}],\n  \"invites\": [{\"id\": \"0a1b…\", \"state\": \"open\", \"expires\": 1795700000}],\n" +
				"  \"library\": {\"master\": \"marco-nas\", \"entries\": 4912, \"films\": 3904, \"episodes\": 1008, \"failed\": 0,\n" +
				"    \"aligning\": {\"done\": 1240, \"total\": 4912, \"block\": 7, \"blocks\": 25, \"rate\": 38.0},\n" +
				"    \"recent\": [{\"sign\": \"+\", \"title\": \"Dune Part Two (2024)\", \"resolution\": \"2160p\", \"what\": \"added\", \"at\": 1795600000}]}\n}\n\n" +
				"Each friend has \"library\" when it has a role with this node: {\"side\": \"master\" (it sends its library) or \"slave\" (it gets this node's), " +
				"\"state\": proposed | offered | active | released | refused, \"since\", \"proposed\", \"expires\", \"refused\": has_master | has_slaves, " +
				"\"entries\", \"waiting\", \"aligned_at\", \"last_change\"}. On a master, the root \"library\" has \"entries\" (the library its slaves get; \"films\", \"episodes\" and \"failed\" are a slave's only) and lists \"slaves\": " +
				"[{\"name\", \"state\": aligning | in_sync | behind | offline, \"entries\", \"total\", \"waiting\", \"last_sent\", \"offline_since\"}].",
			OK:     200,
			Errors: []Status{{503, "friends_disabled"}},
		},
		{
			Method: "POST", Path: "/api/friends/invite", Summary: "Create a one-time invitation code",
			Desc:     "Valid 48 hours, carries this node's public address. The code is shown only here.",
			Example:  "curl -X POST {{ORIGIN}}/api/friends/invite",
			Response: "{\"id\": \"0a1b…\", \"code\": \"…\", \"expires\": 1795700000}",
			OK:       200,
			Errors:   []Status{{403, "no Control Panel session"}, {503, "friends_disabled or public_address_unknown"}},
		},
		{
			Method: "DELETE", Path: "/api/friends/invites/{id}", Summary: "Withdraw an unused invitation",
			Desc:    "id is the hex id from GET /api/friends or the creation answer. An undecided request on it is dropped.",
			Example: "curl -X DELETE {{ORIGIN}}/api/friends/invites/0a1b…",
			OK:      204,
			Errors:  []Status{{403, "no Control Panel session"}, {404, "not_found (unknown, already used or already decided)"}, {500, "store"}},
		},
		{
			Method: "POST", Path: "/api/friends/preview", Summary: "Read who an invitation comes from",
			Desc: "Contacts the inviting node (up to about 60 s) without using the code. declared_name is what that node says about itself: " +
				"the hello is not authenticated, so check it with the person.",
			ParamsIn: "body",
			Params:   []Param{{"code", "string", true, "the invitation code"}},
			Example:  "curl -X POST -d '{\"code\":\"…\"}' {{ORIGIN}}/api/friends/preview",
			Response: "{\"declared_name\": \"anna\", \"expires\": 1795700000, \"addr\": \"81.1.1.1:6881\"}",
			OK:       200,
			Errors:   []Status{{400, "bad_json or bad_code"}, {403, "no Control Panel session"}, {409, "expired (expired or already used)"}, {502, "unreachable"}},
		},
		{
			Method: "POST", Path: "/api/friends/join", Summary: "Use an invitation code",
			Desc: "Sends the pairing request to the inviting node (up to about 60 s); the inviter decides later. 202 with pending true: the request " +
				"is saved but the answer was lost, it is retried automatically. The name sent is this node's name (PUT /api/friends/self).",
			ParamsIn: "body",
			Params:   []Param{{"code", "string", true, "the invitation code"}},
			Example:  "curl -X POST -d '{\"code\":\"…\"}' {{ORIGIN}}/api/friends/join",
			Response: "{\"request_id\": 7}",
			OK:       202,
			Errors:   []Status{{400, "bad_json or bad_code"}, {403, "no Control Panel session"}, {409, "expired or own_invite"}, {502, "unreachable"}, {503, "public_address_unknown"}},
		},
		{
			Method: "POST", Path: "/api/friends/requests/{id}/approve", Summary: "Accept an incoming request",
			Desc:    "Records the decision and answers at once; the delivery to the joiner runs in the background and is retried for 48 hours.",
			Example: "curl -X POST {{ORIGIN}}/api/friends/requests/3/approve",
			OK:      202,
			Errors:  []Status{{400, "bad_id"}, {403, "no Control Panel session"}, {404, "not_found"}, {409, "already_decided the other way"}},
		},
		{
			Method: "POST", Path: "/api/friends/requests/{id}/decline", Summary: "Refuse an incoming request",
			Desc:    "As approve; the invitation is consumed.",
			Example: "curl -X POST {{ORIGIN}}/api/friends/requests/3/decline",
			OK:      202,
			Errors:  []Status{{400, "bad_id"}, {403, "no Control Panel session"}, {404, "not_found"}, {409, "already_decided the other way"}},
		},
		{
			Method: "DELETE", Path: "/api/friends/{name}", Summary: "Remove a friend",
			Desc:    "Tells the friend if reachable (up to about 60 s), deletes the pairing and closes its connections.",
			Example: "curl -X DELETE {{ORIGIN}}/api/friends/bruno",
			OK:      204,
			Errors:  []Status{{403, "no Control Panel session"}, {404, "not_found"}},
		},
		{
			Method: "POST", Path: "/api/friends/library/{name}", Summary: "Propose to send this node's library to a friend",
			Desc: "The friend becomes a library slave only once it accepts from its own Control Panel (within 48 h): its movie, TV and " +
				"watchlist syncs then stop and its library mirrors this node's. Nothing changes if the friend is unreachable.",
			Example: "curl -X POST {{ORIGIN}}/api/friends/library/giulia-pi",
			OK:      202,
			Errors: []Status{{403, "no Control Panel session"}, {404, "not_found"}, {409, "has_master (the friend, or this node, gets a library from another friend), " +
				"has_slaves (the friend sends its library to others), library_role (a role with this friend exists)"}, {502, "unreachable"}, {503, "library_disabled"}},
		},
		{
			Method: "POST", Path: "/api/friends/library/{name}/accept", Summary: "Accept a friend's proposal to send its library",
			Desc:    "This node's movie, TV and watchlist syncs stop and its library receives the friend's, first whole, then every change. Titles already here stay.",
			Example: "curl -X POST {{ORIGIN}}/api/friends/library/marco-nas/accept",
			OK:      202,
			Errors:  []Status{{403, "no Control Panel session"}, {404, "not_found"}, {409, "offer_gone (withdrawn or expired), has_master, has_slaves"}, {502, "unreachable"}, {503, "library_disabled"}},
		},
		{
			Method: "DELETE", Path: "/api/friends/library/{name}", Summary: "End the library role with a friend",
			Desc: "By state: withdraws a proposal, declines one, leaves the master (received titles stay, the syncs come back with " +
				"the saved schedule) or releases a slave (told now, or at its next contact).",
			Example: "curl -X DELETE {{ORIGIN}}/api/friends/library/marco-nas",
			OK:      204,
			Errors:  []Status{{403, "no Control Panel session"}, {404, "not_found (no role with this friend)"}},
		},
		{
			Method: "POST", Path: "/api/friends/reset-encryption/{name}", Summary: "Speak in clear again to a friend that encrypted",
			Desc: "After a first encrypted contact this node refuses plaintext from the friend and never falls back to it, even after a restart " +
				"(\"secure\": true in GET /api/friends). If the friend went back to an older Tiramisu version, the two nodes refuse each other: " +
				"this forgets the flag, so the next contact negotiates again (encrypted if the friend can, signed plaintext otherwise). " +
				"On a friend that is not flagged it does nothing and still answers 204.",
			Example: "curl -X POST {{ORIGIN}}/api/friends/reset-encryption/bruno",
			OK:      204,
			Errors:  []Status{{403, "no Control Panel session"}, {404, "not_found"}},
		},
		{
			Method: "PUT", Path: "/api/friends/self", Summary: "Set this node's name",
			Desc:     "The name friends see, announced in future invitations and joins. Up to 64 bytes, no control characters.",
			ParamsIn: "body",
			Params:   []Param{{"name", "string", true, "the new name"}},
			Example:  "curl -X PUT -d '{\"name\":\"anna\"}' {{ORIGIN}}/api/friends/self",
			OK:       204,
			Errors:   []Status{{400, "bad_json or bad_name"}, {403, "no Control Panel session"}},
		},
	}},
	{ID: "player", Name: "Player", Desc: "Pair a Tiramisu player app, then list and read the library, report playback, keep watch progress and get a credential for the media server. The device starts a pairing and shows its code; the user approves it in the Control Panel, signed in, and the device collects its player token once. " +
		"Pairings live in memory for 10 minutes. A player token opens /api/player/v1 and POST /api/library/remove only, and is required there even with sign-in off; revoke it with DELETE /api/auth/tokens/{id}. Errors are {\"error\":\"…\"}.", Endpoints: []Endpoint{
		{
			Method: "POST", Path: "/api/player/v1/pair", Summary: "Start a pairing",
			Desc: "Needs no token. The code is shown on the device and next to the request in the Control Panel, to match the two. " +
				"Five starts per minute per address; at most 8 pairings wait at once, the oldest is dropped first.",
			ParamsIn: "body",
			Params:   []Param{{"name", "string", true, "the device's name, 1-53 characters, no control characters; the token is named \"<name> (Apple TV)\""}},
			Example:  "curl -X POST -d '{\"name\":\"Living Room\"}' {{ORIGIN}}/api/player/v1/pair",
			Response: "{\"id\": \"Vb3kQx…\", \"code\": \"483 912\", \"expires_in\": 600}",
			OK:       201,
			Errors:   []Status{{400, "bad json or bad name"}, {429, "too many pairing requests from this address"}},
		},
		{
			Method: "GET", Path: "/api/player/v1/pair/{id}", Summary: "Poll a pairing",
			Desc: "Needs no token: the id is the secret. 202 {\"state\": \"pending\"} while waiting; 200 with the token once approved, and only once: " +
				"the token is created by this poll and the next one answers 404. tmdb_key is the TMDB key the engine uses, for artwork; " +
				"mdblist_key is the MDBList key (mdblist_api_key), for ratings, empty when unset. Keys set later: GET /api/player/v1/keys.",
			Example:  "curl {{ORIGIN}}/api/player/v1/pair/Vb3kQx…",
			Response: "{\"state\": \"pending\"}\n\n{\"state\": \"approved\", \"token\": \"tmr_…\", \"tmdb_key\": \"…\", \"mdblist_key\": \"…\"}",
			OK:       200,
			Errors:   []Status{{404, "unknown, expired, denied or already collected"}, {500, "the token could not be created; the pairing stays approved, poll again"}},
		},
		{
			Method: "GET", Path: "/api/player/v1/pairings", Summary: "List the pairings waiting for a decision",
			Desc: "Control Panel session only (or sign-in off); no token opens it. created is unix time; ca_fingerprint is the SHA-256 " +
				"of the local CA the engine serves HTTPS with, colon hex, the one certificate the app pins; empty without HTTPS " +
				"or with your own certificate (the app then relies on system trust).",
			Example:  "curl {{ORIGIN}}/api/player/v1/pairings",
			Response: "[{\"id\": \"Vb3kQx…\", \"name\": \"Living Room\", \"code\": \"483 912\", \"ip\": \"192.168.1.50\", \"created\": 1796400000, \"ca_fingerprint\": \"3A:F1:…\"}]",
			OK:       200,
			Errors:   []Status{{401, "no Control Panel session"}},
		},
		{
			Method: "POST", Path: "/api/player/v1/pairings/{id}/approve", Summary: "Approve a pairing",
			Desc:    "Marks it approved; the device's next poll creates and collects the player token. Control Panel session only.",
			Example: "curl -X POST {{ORIGIN}}/api/player/v1/pairings/Vb3kQx…/approve",
			OK:      204,
			Errors:  []Status{{401, "no Control Panel session"}, {404, "unknown, expired or already decided"}},
		},
		{
			Method: "POST", Path: "/api/player/v1/pairings/{id}/deny", Summary: "Refuse a pairing",
			Desc:    "Drops it: the device's next poll answers 404. Control Panel session only.",
			Example: "curl -X POST {{ORIGIN}}/api/player/v1/pairings/Vb3kQx…/deny",
			OK:      204,
			Errors:  []Status{{401, "no Control Panel session"}, {404, "unknown, expired or already decided"}},
		},
		{
			Method: "GET", Path: "/api/player/v1/file", Summary: "Read a title's bytes",
			Desc: "Player token required. Standard HTTP ranges (bytes=a-b, bytes=-n) and HEAD for the size; Accept-Ranges: bytes. " +
				"Each session keeps one open file, shared by its concurrent requests; it closes 90 s after the session's last request ends, " +
				"or as soon as the session asks for another title. Use one session id per playback.",
			ParamsIn: "query",
			Params: []Param{
				{"path", "string", true, "the title's library FUSE path, e.g. movies/Dune (2021)/Dune.mkv"},
				{"session", "string", true, "an id the player picks for this playback, up to 128 bytes"},
			},
			Example: "curl -H 'Authorization: Bearer tmr_…' -H 'Range: bytes=0-1023' '{{ORIGIN}}/api/player/v1/file?path=movies%2FDune%20(2021)%2FDune.mkv&session=7f3a'",
			OK:      206,
			Errors: []Status{{400, "session missing or too long"}, {401, "no valid token"}, {403, "not a player token"},
				{404, "not a library title"}, {416, "range not satisfiable"}, {503, "library not mounted, or the title could not be opened"}},
		},
		{
			Method: "GET", Path: "/api/player/v1/titles", Summary: "List the library's titles",
			Desc: "Player token required. Every movie and episode, newest first; path is the id the other player endpoints take. " +
				"kind is movie or episode; episodes carry show, show_imdb (when the engine knows it), season and episode, and year is the show's. " +
				"added_ns is when the title entered the library; ready is false when the reaper found no peers for the release. " +
				"The list is rebuilt at most every 30 s. etag names the full list, also with since: send it back as If-None-Match for a 304 when nothing changed. " +
				"Use since for quick refreshes and the full list to notice removals. " +
				"cursor (also in the X-Titles-Cursor header, on a 304 too) marks this list for /api/player/v1/titles/changes; " +
				"a response with since carries none, as it is not the whole list. Fields are only ever added.",
			ParamsIn: "query",
			Params:   []Param{{"since", "integer", false, "only titles with added_ns greater than this"}},
			Example:  "curl -H 'Authorization: Bearer tmr_…' '{{ORIGIN}}/api/player/v1/titles?since=1796400000000000000'",
			Response: "{\"titles\": [{\"path\": \"tv/Dark (2017)/Season.01/1a2b3c4d_Dark_S01E02.mkv\", \"kind\": \"episode\", \"show\": \"Dark\", " +
				"\"show_imdb\": \"tt5753856\", \"season\": 1, \"episode\": 2, \"year\": 2017, \"size\": 1862270976, \"added_ns\": 1796400123000000000, \"ready\": true}], " +
				"\"etag\": \"9f2c…\", \"cursor\": \"3fa9c1d2e4b5.42\"}",
			OK: 200,
			Errors: []Status{{304, "If-None-Match equals the current etag"}, {400, "since is not a non-negative integer"},
				{401, "no valid token"}, {403, "not a player token"}, {503, "the library could not be read"}},
		},
		{
			Method: "GET", Path: "/api/player/v1/titles/changes", Summary: "List the titles changed since a cursor",
			Desc: "Player token required. What changed in the title list after cursor, oldest first: a title added or with any field changed " +
				"(ready included) comes with its current fields, a title gone comes with removed. Apply them in order and keep the cursor returned. " +
				"The list is rebuilt first when it is over 30 s old (a failed rebuild keeps the previous one). The log lives in memory: after a restart, or for a cursor that is too old or unknown, reset is true " +
				"and changes is empty; fetch /api/player/v1/titles again and keep its cursor.",
			ParamsIn: "query",
			Params:   []Param{{"cursor", "string", true, "the cursor of /api/player/v1/titles or of the previous call"}},
			Example:  "curl -H 'Authorization: Bearer tmr_…' '{{ORIGIN}}/api/player/v1/titles/changes?cursor=3fa9c1d2e4b5.42'",
			Response: "{\"cursor\": \"3fa9c1d2e4b5.44\", \"reset\": false, \"changes\": [{\"path\": \"movies/Dune_2021_1080p_1a2b3c4d.mkv\", \"removed\": true}, " +
				"{\"path\": \"movies/Dune_2021_2160p_5e6f7a8b.mkv\", \"title\": {\"path\": \"movies/Dune_2021_2160p_5e6f7a8b.mkv\", \"kind\": \"movie\", " +
				"\"imdb\": \"tt1160419\", \"year\": 2021, \"size\": 61203456789, \"added_ns\": 1796400123000000000, \"ready\": true}}]}",
			OK:     200,
			Errors: []Status{{400, "cursor missing"}, {401, "no valid token"}, {403, "not a player token"}, {503, "the library could not be read"}},
		},
		{
			Method: "POST", Path: "/api/player/v1/events", Summary: "Report playback events",
			Desc: "Player token required. start and progress tell the engine the title is playing and raise its download priority (repeats are harmless); " +
				"pause changes nothing in the engine; stop ends the playback. The title must have been opened through /api/player/v1/file first. " +
				"An event that carries both position and duration (seconds) also stores them as the title's watch state when it has an IMDb id; the watched flag is left as it was. " +
				"Without both, stored progress is left alone. " +
				"A stop answers with the header X-Stall-Notice: 1 when the stall notice took the place of part of the film: drop the bytes cached from that playback.",
			ParamsIn: "body",
			Params: []Param{
				{"session", "string", true, "the session id used for /api/player/v1/file, up to 128 bytes"},
				{"path", "string", true, "the title's library FUSE path"},
				{"event", "string", true, "start, progress, pause or stop"},
				{"position", "number", false, "playback position in seconds"},
				{"duration", "number", false, "title duration in seconds"},
			},
			Example: "curl -X POST -H 'Authorization: Bearer tmr_…' -d '{\"session\":\"7f3a\",\"path\":\"movies/Dune (2021)/Dune.mkv\",\"event\":\"progress\",\"position\":123.4,\"duration\":9300}' {{ORIGIN}}/api/player/v1/events",
			OK:      204,
			Errors: []Status{{400, "malformed body, session missing, unknown event, negative time or position more than 1 s past duration"}, {401, "no valid token"}, {403, "not a player token"},
				{404, "not a library title"}, {409, `{"error":"not open"}: the title has no playback yet, read it first`}, {413, "body over 4 KiB"},
				{500, "the engine refused the change"}},
		},
		{
			Method: "GET", Path: "/api/player/v1/watch", Summary: "List watch states",
			Desc: "Player token required. Where each title was left, keyed by IMDb id: ttNNNNNNN for a film, the show's id plus :SxxEyy for an episode. " +
				"Positions are seconds, updated is Unix seconds. States outlive the release: a title replaced or removed keeps its row.",
			Example:  "curl -H 'Authorization: Bearer tmr_…' {{ORIGIN}}/api/player/v1/watch",
			Response: "{\"items\": [{\"key\": \"tt5753856:S01E02\", \"position\": 1312.5, \"duration\": 3120, \"watched\": false, \"updated\": 1796400123}]}",
			OK:       200,
			Errors:   []Status{{401, "no valid token"}, {403, "not a player token"}, {503, "the state DB could not be read"}},
		},
		{
			Method: "PUT", Path: "/api/player/v1/watch", Summary: "Store a watch state",
			Desc:     "Player token required. Replaces the item's state, watched flag included. updated defaults to now.",
			ParamsIn: "body",
			Params: []Param{
				{"key", "string", true, "ttNNNNNNN (7-10 digits) or ttNNNNNNN:SxxEyy (2-3 digit episode, the show's id)"},
				{"position", "number", true, "seconds"},
				{"duration", "number", true, "seconds"},
				{"watched", "boolean", false, "the app decides when a title counts as watched"},
				{"updated", "integer", false, "Unix seconds"},
			},
			Example: "curl -X PUT -H 'Authorization: Bearer tmr_…' -d '{\"key\":\"tt1160419\",\"position\":9100,\"duration\":9300,\"watched\":true}' {{ORIGIN}}/api/player/v1/watch",
			OK:      204,
			Errors: []Status{{400, "malformed body, bad key, negative value or position more than 1 s past duration"}, {401, "no valid token"}, {403, "not a player token"},
				{413, "body over 4 KiB"}, {503, "the state DB could not be written"}},
		},
		{
			Method: "GET", Path: "/api/player/v1/mediaserver", Summary: "Get a credential for the media server",
			Desc: "Player token required. A credential of this device's own for the configured Plex or Jellyfin, so the app plays from it directly; Tiramisu's admin token never leaves the server. " +
				"Plex: a transient token from the server (up to 48 h, gone if Plex restarts), served from cache until an hour before expires_at. " +
				"Jellyfin: an API key named Tiramisu-<token id> <device>, reused on every call, expires_at 0, deleted when the player token is revoked. " +
				"A media server configured as localhost is answered with the host the device reached Tiramisu on. After a 401 from the media server, call again with refresh=1.",
			ParamsIn: "query",
			Params:   []Param{{"refresh", "string", false, "1 skips the cache and asks the media server again"}},
			Example:  "curl -H 'Authorization: Bearer tmr_…' {{ORIGIN}}/api/player/v1/mediaserver",
			Response: "{\"type\": \"plex\", \"url\": \"http://192.168.1.5:32400\", \"name\": \"Living Room\", \"token\": \"transient-…\", \"expires_at\": 1796569200}",
			OK:       200,
			Errors: []Status{{401, "no valid token"}, {403, "not a player token"}, {404, "no media server configured"},
				{502, "the media server could not be reached or refused the admin token"}},
		},
		{
			Method: "GET", Path: "/api/player/v1/keys", Summary: "Get the API keys the app uses",
			Desc: "Player token required. The same keys the pairing hands out, read from the current configuration, so a paired device picks up a key set or changed later " +
				"without pairing again. tmdb_key is for artwork, mdblist_key (mdblist_api_key) for ratings; a key not set is an empty string.",
			Example:  "curl -H 'Authorization: Bearer tmr_…' {{ORIGIN}}/api/player/v1/keys",
			Response: "{\"tmdb_key\": \"…\", \"mdblist_key\": \"…\"}",
			OK:       200,
			Errors:   []Status{{401, "no valid token"}, {403, "not a player token"}},
		},
		{
			Method: "GET", Path: "/api/player/v1/title", Summary: "Get what the engine knows of a film file",
			Desc: "Player token required. The facts the Library drawer shows: ready is instant (head and tail on the SSD), cold or dead (no peers); " +
				"the torrent name, size, duration and average bitrate read from the MKV header on the SSD, head bytes cached and whether the tail is, " +
				"when it was added and last played, and the failed swarm checks. Films only.",
			Params:   []Param{{"path", "string", true, "the FUSE-relative path, as /api/player/v1/titles lists it"}},
			ParamsIn: "query",
			Example:  "curl -H 'Authorization: Bearer tmr_…' '{{ORIGIN}}/api/player/v1/title?path=movies%2FDune_2021_2160p_DV_1a2b3c4d.mkv'",
			Response: "{\"ready\": \"instant\", \"release\": \"Dune.2021.2160p…\", \"tags\": [\"4K\", \"DV\"], \"audio\": [\"Atmos\"], \"size\": 61203456789, \"duration_sec\": 9339, \"bitrate_kbps\": 52421, \"head_bytes\": 67108864, \"tail_ready\": true, \"added_ns\": 1764500000000000000, \"last_used\": 1764900000}",
			OK:       200,
			Errors:   []Status{{400, "path missing"}, {401, "no valid token"}, {403, "not a player token"}, {404, "no film at that path"}},
		},
		{
			Method: "POST", Path: "/api/player/v1/watchlist", Summary: "Ask for a title the library lacks",
			Desc: "Player token required. The engine finds the title and files it by itself, with the deployment's own quality profile: a film, or every aired season of a show, " +
				"skipping the episodes already there. The answer comes before the work starts and says only that the request was taken; the title appears in /api/player/v1/titles when it is ready to play. " +
				"With movie_require_home_release on, a film without a confirmed digital or physical release date in the past is not looked for. " +
				"A title already being worked on or already in the library is accepted too, and nothing is done twice. When nothing suitable is found the request ends: ask again later. " +
				"Nothing is filed when the two ids are of two different titles, or when the library has another show of the same name. " +
				"Requests in progress do not survive a restart of the engine. The title is filed under its TMDB name.",
			ParamsIn: "body",
			Params: []Param{
				{"type", "string", true, "movie or tv"},
				{"tmdb_id", "integer", false, "TMDB id; this or imdb_id is required"},
				{"imdb_id", "string", false, "ttNNNNNNN (7-10 digits); this or tmdb_id is required"},
				{"title", "string", false, "the title as the app shows it, for the engine's log"},
				{"year", "integer", false, "release or first-air year, for the engine's log"},
			},
			Example:  "curl -X POST -H 'Authorization: Bearer tmr_…' -d '{\"type\":\"movie\",\"tmdb_id\":438631,\"imdb_id\":\"tt1160419\",\"title\":\"Dune\",\"year\":2021}' {{ORIGIN}}/api/player/v1/watchlist",
			Response: "{\"status\": \"accepted\"}",
			OK:       202,
			Errors: []Status{{400, "malformed body, unknown type, bad id or no id at all"}, {401, "no valid token"}, {403, "not a player token"},
				{409, "this library comes from a friend and cannot be changed here"}, {413, "body over 4 KiB"},
				{503, "no TMDB key, or the engine is stopping"}},
		},
	}},
}
