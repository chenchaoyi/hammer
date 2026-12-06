# Profiles, Templates & Data Pools

Use a traffic profile whenever you need weighted multi-endpoint mixes, per-call assertions, or reusable test definitions. Pass it with `-profile file.json` or stream it over stdin with `-profile -`.

## Profile Format

`hammer` accepts either a **JSON array** (recommended) or a **concatenated stream of JSON objects**. JSON keys are case-insensitive.

```json
[
  {
    "Name": "get-user",
    "Weight": 70,
    "Method": "GET",
    "URL": "https://api.example.com/v1/users/{{ data \"user_id\" }}",
    "Headers": {
      "Authorization": "Bearer {{ data \"token\" }}",
      "X-Request-Id": "{{ uuid }}"
    },
    "ExpectStatus": [200],
    "ExpectContains": "\"status\":\"ok\""
  },
  {
    "Name": "create-order",
    "Weight": 30,
    "Method": "POST",
    "URL": "https://api.example.com/v1/orders",
    "Type": "REST",
    "Body": "{\"orderId\":\"ord-{{ seq }}\",\"region\":\"{{ pickOne \"us\" \"eu\" \"ap\" }}\"}",
    "ExpectNotContains": "\"error\""
  }
]
```

### Call Fields

| Field | Required | Description |
|---|---|---|
| `Name` | no | Friendly label shown in `per_call` text & JSON reports. |
| `Weight` | yes | Positive number; call probability is `Weight / sum(Weight)`. |
| `Method` | yes | HTTP method (`GET`, `POST`, `PUT`, `PATCH`, `DELETE`, …). |
| `URL` | yes | Request URL including scheme. Supports `{{ }}` templating. |
| `Body` | no | Request body string. Supports `{{ }}` templating. |
| `Type` | no | Content-Type hint: `"REST"` → `application/json; charset=utf-8`, `"WWW"` → `application/x-www-form-urlencoded`, or any raw value (casing preserved). |
| `Headers` | no | Map of per-call headers (supports templating & `Host` override). Wins over `Type` and global CLI `-header` flags. |
| `ExpectStatus` | no | Explicit allowlist of HTTP status codes for this call (overrides default 2xx/3xx and `-ok`). |
| `ExpectContains` | no | Fail the request (`assertion`) if response body does not contain this substring. |
| `ExpectNotContains` | no | Fail the request (`assertion`) if response body contains this substring. |
| `ExpectJSON` | no | Map of dot-separated JSON field paths to expected stringified scalar values (e.g. `{"code": "0", "data.status": "ok"}`). |

> **IDE Autocomplete & Validation**: Reference [schemas/profile.schema.json](../schemas/profile.schema.json) in your editor (VS Code / JetBrains) for schema validation and field completion.
>
> **Global defaults**: CLI `-header`, `-expect-body-contains`, `-expect-body-not-contains`, and `-expect-json` automatically apply as defaults to every call in `-profile` mode without overwriting call-specific settings.

## Template Functions

`URL`, `Body`, and `Headers` values are compiled once at load time with Go's `text/template`. Fields without `{{` have zero per-request overhead. Invalid templates fail immediately at startup.

| Function | Returns | Example |
|---|---|---|
| `uuid` | Random UUID v4 | `{{ uuid }}` |
| `randInt N` | Random int in `[0, N)` (`N > 0`) | `{{ randInt 100000 }}` |
| `randIntRange LO HI` | Random int in `[LO, HI)` (`HI > LO`) | `{{ randIntRange 100 999 }}` |
| `randString N` | Random alphanumeric string of length `N` | `{{ randString 12 }}` |
| `pickOne A B C ...` | One argument chosen at random | `{{ pickOne "us" "eu" "ap" }}` |
| `now` | Current Unix timestamp in seconds | `{{ now }}` |
| `nowNano` | Current Unix timestamp in nanoseconds | `{{ nowNano }}` |
| `env "VAR"` | Environment variable value (`os.Getenv`) | `{{ env "API_TOKEN" }}` |
| `seq` | Monotonically increasing counter (`1, 2, 3, …`) | `ord-{{ seq }}` |
| `pickFile "path"` | Random non-empty line from file (cached in RAM) | `{{ pickFile "ids.txt" }}` |
| `nextFile "path"` | Next non-empty line round-robin (cached in RAM) | `{{ nextFile "ids.txt" }}` |
| `data "col"` | Column `"col"` from the current request's `-data` CSV row | `{{ data "user_id" }}` |

## CSV & File Data Pools

Random IDs often miss caches or hit non-existent records. Use `-data` with a CSV file so every request uses real, correlated test records:

`users.csv`:
```csv
user_id,token
1001,tok_alice
1002,tok_bob
```

```shell
hammer -url 'https://api.example.com/v1/users/{{ data "user_id" }}' \
       -header 'Authorization: Bearer {{ data "token" }}' \
       -data users.csv -rps 50 -duration 10s
```

All `{{ data "..." }}` calls across URL, Body, and Headers of a single request draw from the **same CSV row** (iterated lock-free round-robin).

For single-column lists (e.g. product IDs), use `{{ pickFile "skus.txt" }}` (random) or `{{ nextFile "skus.txt" }}` (round-robin) directly without `-data`.

## Preview Before Sending (`-dry-run`)

Always verify complex templates or CSV bindings without sending real traffic:

```shell
hammer -profile mix.json -data users.csv -dry-run
hammer -profile mix.json -data users.csv -dry-run -output json
```
