package main

import (
	"fmt"
	"io"
	"os"
)

func runCompletion(args []string) int {
	if len(args) != 1 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		out := os.Stderr
		code := exitUsage
		if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
			out = os.Stdout
			code = exitOK
		}
		fmt.Fprint(out, `hammer completion — generate shell completion scripts

Usage:
  hammer completion <bash|zsh|fish>

Setup:
  bash: source <(hammer completion bash)
  zsh:  eval "$(hammer completion zsh)"
  fish: hammer completion fish | source
`)
		return code
	}

	if err := writeCompletion(os.Stdout, args[0]); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return exitUsage
	}
	return exitOK
}

func writeCompletion(w io.Writer, shell string) error {
	switch shell {
	case "bash":
		_, err := io.WriteString(w, bashCompletionScript)
		return err
	case "zsh":
		_, err := io.WriteString(w, zshCompletionScript)
		return err
	case "fish":
		_, err := io.WriteString(w, fishCompletionScript)
		return err
	default:
		return fmt.Errorf("unsupported shell %q (expected bash, zsh, or fish)", shell)
	}
}

const bashCompletionScript = `# bash completion for hammer
_hammer_completions() {
  local cur prev subcmd
  cur="${COMP_WORDS[COMP_CWORD]}"
  prev="${COMP_WORDS[COMP_CWORD-1]}"
  subcmd="${COMP_WORDS[1]}"

  local subcmds="compare probe from-curl selftest update completion version help"
  local main_flags="-url -profile -method -body -content-type -header -data -rps -duration -requests -n -warmup -ramp-up -stages -drain -max-concurrency -timeout -slow -proxy -insecure -http1 -disable-keepalive -disable-compression -no-trace -no-redirect -cert -key -cacert -ok -expect-body-contains -expect-body-not-contains -expect-json -max-error-rate -max-p50 -max-p95 -max-p99 -output -json -json-out -stats-addr -dry-run -quiet -debug -version -h"

  if [[ ${COMP_CWORD} -eq 1 && ${cur} != -* ]]; then
    COMPREPLY=( $(compgen -W "${subcmds}" -- "${cur}") )
    return 0
  fi

  case "${subcmd}" in
    compare)
      case "${prev}" in
        -output) COMPREPLY=( $(compgen -W "text json markdown" -- "${cur}") ); return 0 ;;
      esac
      COMPREPLY=( $(compgen -W "-output -json -max-p50-regression -max-p95-regression -max-p99-regression -max-rps-drop -max-error-delta -h" -- "${cur}") )
      return 0
      ;;
    probe)
      case "${prev}" in
        -output) COMPREPLY=( $(compgen -W "text json" -- "${cur}") ); return 0 ;;
        -method) COMPREPLY=( $(compgen -W "GET POST PUT PATCH DELETE HEAD OPTIONS" -- "${cur}") ); return 0 ;;
        -content-type) COMPREPLY=( $(compgen -W "REST WWW application/json application/xml" -- "${cur}") ); return 0 ;;
      esac
      COMPREPLY=( $(compgen -W "-url -profile -method -body -content-type -header -data -start-rps -step-rps -max-rps -adaptive -precision -step-duration -warmup -drain -timeout -slow -proxy -insecure -http1 -disable-keepalive -disable-compression -no-trace -no-redirect -cert -key -cacert -max-concurrency -ok -expect-body-contains -expect-body-not-contains -expect-json -max-error-rate -max-p50 -max-p95 -max-p99 -output -json -quiet -h" -- "${cur}") )
      return 0
      ;;
    from-curl)
      case "${prev}" in
        -format) COMPREPLY=( $(compgen -W "profile cmd" -- "${cur}") ); return 0 ;;
      esac
      COMPREPLY=( $(compgen -W "-format -name -weight -h" -- "${cur}") )
      return 0
      ;;
    selftest)
      case "${prev}" in
        -output) COMPREPLY=( $(compgen -W "text json" -- "${cur}") ); return 0 ;;
      esac
      COMPREPLY=( $(compgen -W "-output -json -h" -- "${cur}") )
      return 0
      ;;
    update)
      case "${prev}" in
        -output) COMPREPLY=( $(compgen -W "text json" -- "${cur}") ); return 0 ;;
        -mirror) COMPREPLY=( $(compgen -W "auto github ghproxy" -- "${cur}") ); return 0 ;;
      esac
      COMPREPLY=( $(compgen -W "-check -version -y -yes -mirror -output -json -h" -- "${cur}") )
      return 0
      ;;
    completion)
      COMPREPLY=( $(compgen -W "bash zsh fish" -- "${cur}") )
      return 0
      ;;
    help)
      COMPREPLY=( $(compgen -W "${subcmds}" -- "${cur}") )
      return 0
      ;;
  esac

  case "${prev}" in
    -output) COMPREPLY=( $(compgen -W "text json" -- "${cur}") ); return 0 ;;
    -method) COMPREPLY=( $(compgen -W "GET POST PUT PATCH DELETE HEAD OPTIONS" -- "${cur}") ); return 0 ;;
    -content-type) COMPREPLY=( $(compgen -W "REST WWW application/json application/xml" -- "${cur}") ); return 0 ;;
  esac

  COMPREPLY=( $(compgen -W "${main_flags}" -- "${cur}") )
}
complete -F _hammer_completions hammer
`

const zshCompletionScript = `#compdef hammer
_hammer() {
  local -a subcmds
  subcmds=(
    'compare:Diff two JSON reports and check regressions'
    'probe:Automatically find max safe RPS within SLOs'
    'from-curl:Convert a curl command into a hammer profile or CLI command'
    'selftest:Smoke-test this binary with no external target'
    'update:Self-update hammer to the latest release'
    'completion:Generate shell completion scripts'
    'version:Print version and exit'
    'help:Show usage help'
  )

  if (( CURRENT == 2 )) && [[ "${words[2]}" != -* ]]; then
    _describe 'subcommand' subcmds
    return
  fi

  case "${words[2]}" in
    completion)
      _values 'shell' bash zsh fish
      return
      ;;
    help)
      _describe 'subcommand' subcmds
      return
      ;;
    compare)
      _arguments \
        '-output[output format]:format:(text json markdown)' \
        '-json[emit JSON output]' \
        '-max-p50-regression[max p50 regression percent]:pct:' \
        '-max-p95-regression[max p95 regression percent]:pct:' \
        '-max-p99-regression[max p99 regression percent]:pct:' \
        '-max-rps-drop[max achieved RPS drop percent]:pct:' \
        '-max-error-delta[max error rate delta]:fraction:' \
        '*:report file:_files -g "*.json"'
      return
      ;;
    probe)
      _arguments \
        '-url[target URL]:url:' \
        '-profile[profile JSON file]:file:_files -g "*.json"' \
        '-method[HTTP method]:method:(GET POST PUT PATCH DELETE HEAD OPTIONS)' \
        '-body[request body or @file]:body:' \
        '-content-type[Content-Type hint or value]:type:(REST WWW application/json)' \
        '*-header[HTTP header Key: Value]:header:' \
        '-data[CSV data pool file]:file:_files -g "*.csv"' \
        '-start-rps[starting RPS]:rps:' \
        '-step-rps[RPS increment per step]:rps:' \
        '-max-rps[maximum RPS ceiling]:rps:' \
        '-adaptive[exponential doubling + binary search mode]' \
        '-precision[adaptive convergence precision]:rps:' \
        '-step-duration[duration per step]:duration:' \
        '-warmup[warmup duration]:duration:' \
        '-drain[graceful drain timeout per step]:duration:' \
        '-timeout[per-request HTTP timeout]:duration:' \
        '-slow[slow response threshold]:duration:' \
        '-proxy[HTTP proxy URL]:url:' \
        '-insecure[skip TLS verification]' \
        '-http1[force HTTP/1.1]' \
        '-disable-keepalive[disable keep-alive]' \
        '-disable-compression[disable automatic gzip decompression]' \
        '-no-trace[disable per-request httptrace hooks]' \
        '-no-redirect[do not follow 3xx redirects]' \
        '-cert[client TLS cert PEM]:file:_files' \
        '-key[client TLS key PEM]:file:_files' \
        '-cacert[custom CA PEM]:file:_files' \
        '-max-concurrency[cap in-flight requests]:count:' \
        '-ok[extra OK status codes]:codes:' \
        '-expect-body-contains[require substring in response body]:text:' \
        '-expect-body-not-contains[forbid substring in response body]:text:' \
        '*-expect-json[JSON field assertion path=value]:expr:' \
        '-max-error-rate[SLO max error rate]:fraction:' \
        '-max-p50[SLO max p50 latency]:duration:' \
        '-max-p95[SLO max p95 latency]:duration:' \
        '-max-p99[SLO max p99 latency]:duration:' \
        '-output[output format]:format:(text json)' \
        '-json[emit JSON output]' \
        '-quiet[suppress progress logs]'
      return
      ;;
    from-curl)
      _arguments \
        '-format[output format]:format:(profile cmd)' \
        '-name[optional Call name]:name:' \
        '-weight[call weight]:weight:'
      return
      ;;
    selftest)
      _arguments '-output[output format]:format:(text json)' '-json[emit JSON output]'
      return
      ;;
    update)
      _arguments \
        '-check[check only]' \
        '-version[target tag]:tag:' \
        '-y[skip prompt]' \
        '-yes[skip prompt]' \
        '-mirror[mirror mode]:mode:(auto github ghproxy)' \
        '-output[output format for -check]:format:(text json)' \
        '-json[JSON check output]'
      return
      ;;
  esac

  _arguments \
    '-url[single target URL]:url:' \
    '-profile[traffic profile JSON file]:file:_files -g "*.json"' \
    '-method[HTTP method]:method:(GET POST PUT PATCH DELETE HEAD OPTIONS)' \
    '-body[request body or @file]:body:' \
    '-content-type[Content-Type hint or value]:type:(REST WWW application/json)' \
    '*-header[HTTP header Key: Value]:header:' \
    '-data[CSV data pool file]:file:_files -g "*.csv"' \
    '-rps[target requests per second]:rps:' \
    '-duration[measurement duration]:duration:' \
    '-requests[stop after N requests]:count:' \
    '-n[shorthand for -requests]:count:' \
    '-warmup[warmup duration]:duration:' \
    '-ramp-up[linear ramp-up duration]:duration:' \
    '-stages[staged RPS schedule rps:dur,...]:stages:' \
    '-drain[graceful drain timeout]:duration:' \
    '-max-concurrency[cap in-flight requests]:count:' \
    '-timeout[per-request timeout]:duration:' \
    '-slow[slow response threshold]:duration:' \
    '-proxy[HTTP proxy URL]:url:' \
    '-insecure[skip TLS verification]' \
    '-http1[force HTTP/1.1]' \
    '-disable-keepalive[disable keep-alive]' \
    '-disable-compression[disable automatic gzip decompression]' \
    '-no-trace[disable per-request httptrace hooks]' \
    '-no-redirect[do not follow 3xx redirects]' \
    '-cert[client TLS cert PEM]:file:_files' \
    '-key[client TLS key PEM]:file:_files' \
    '-cacert[custom CA PEM]:file:_files' \
    '-ok[extra OK status codes]:codes:' \
    '-expect-body-contains[require substring in response body]:text:' \
    '-expect-body-not-contains[forbid substring in response body]:text:' \
    '*-expect-json[JSON field assertion path=value]:expr:' \
    '-max-error-rate[SLO max error rate]:fraction:' \
    '-max-p50[SLO max p50 latency]:duration:' \
    '-max-p95[SLO max p95 latency]:duration:' \
    '-max-p99[SLO max p99 latency]:duration:' \
    '-output[report format]:format:(text json)' \
    '-json[emit JSON report to stdout]' \
    '-json-out[write JSON report to file]:file:_files' \
    '-stats-addr[live /stats and /metrics listen addr]:addr:' \
    '-dry-run[validate and preview requests without sending traffic]' \
    '-quiet[suppress progress logs]' \
    '-debug[verbose per-request logs]' \
    '-version[print version]'
}
compdef _hammer hammer
`

const fishCompletionScript = `# fish completion for hammer
complete -c hammer -f -n "__fish_use_subcommand" -a "compare" -d "Diff two JSON reports and check regressions"
complete -c hammer -f -n "__fish_use_subcommand" -a "probe" -d "Find max safe RPS within SLOs"
complete -c hammer -f -n "__fish_use_subcommand" -a "from-curl" -d "Convert curl command to hammer profile/CLI"
complete -c hammer -f -n "__fish_use_subcommand" -a "selftest" -d "Smoke-test this binary"
complete -c hammer -f -n "__fish_use_subcommand" -a "update" -d "Self-update to latest release"
complete -c hammer -f -n "__fish_use_subcommand" -a "completion" -d "Generate shell completions"
complete -c hammer -f -n "__fish_use_subcommand" -a "version" -d "Print version"
complete -c hammer -f -n "__fish_use_subcommand" -a "help" -d "Show help"

# Subcommand arguments
complete -c hammer -f -n "__fish_seen_subcommand_from completion" -a "bash zsh fish"
complete -c hammer -f -n "__fish_seen_subcommand_from help" -a "compare probe from-curl selftest update completion version help"

# Root hammer flags
complete -c hammer -n "__fish_use_subcommand" -o url -r -d "Single target URL"
complete -c hammer -n "__fish_use_subcommand" -o profile -r -d "Traffic profile JSON file"
complete -c hammer -n "__fish_use_subcommand" -o method -xa "GET POST PUT PATCH DELETE HEAD OPTIONS" -d "HTTP method"
complete -c hammer -n "__fish_use_subcommand" -o body -r -d "Request body or @file"
complete -c hammer -n "__fish_use_subcommand" -o content-type -xa "REST WWW application/json application/xml" -d "Content-Type hint or value"
complete -c hammer -n "__fish_use_subcommand" -o header -r -d "HTTP header 'Key: Value' (repeatable)"
complete -c hammer -n "__fish_use_subcommand" -o data -r -d "CSV data pool file"
complete -c hammer -n "__fish_use_subcommand" -o rps -r -d "Target requests per second"
complete -c hammer -n "__fish_use_subcommand" -o duration -r -d "Measurement duration"
complete -c hammer -n "__fish_use_subcommand" -o requests -r -d "Stop after N requests"
complete -c hammer -n "__fish_use_subcommand" -o n -r -d "Shorthand for -requests"
complete -c hammer -n "__fish_use_subcommand" -o warmup -r -d "Warmup duration"
complete -c hammer -n "__fish_use_subcommand" -o ramp-up -r -d "Linear ramp-up duration"
complete -c hammer -n "__fish_use_subcommand" -o stages -r -d "Staged schedule rps:dur,..."
complete -c hammer -n "__fish_use_subcommand" -o drain -r -d "Graceful drain timeout"
complete -c hammer -n "__fish_use_subcommand" -o max-concurrency -r -d "Cap in-flight requests"
complete -c hammer -n "__fish_use_subcommand" -o timeout -r -d "Per-request HTTP timeout"
complete -c hammer -n "__fish_use_subcommand" -o slow -r -d "Slow response threshold"
complete -c hammer -n "__fish_use_subcommand" -o proxy -r -d "HTTP proxy URL"
complete -c hammer -n "__fish_use_subcommand" -o insecure -d "Skip TLS certificate verification"
complete -c hammer -n "__fish_use_subcommand" -o http1 -d "Force HTTP/1.1"
complete -c hammer -n "__fish_use_subcommand" -o disable-keepalive -d "Disable HTTP keep-alive"
complete -c hammer -n "__fish_use_subcommand" -o disable-compression -d "Disable automatic gzip decompression"
complete -c hammer -n "__fish_use_subcommand" -o no-trace -d "Disable per-request httptrace hooks"
complete -c hammer -n "__fish_use_subcommand" -o no-redirect -d "Do not follow 3xx redirects"
complete -c hammer -n "__fish_use_subcommand" -o cert -r -d "Client TLS certificate PEM"
complete -c hammer -n "__fish_use_subcommand" -o key -r -d "Client TLS private key PEM"
complete -c hammer -n "__fish_use_subcommand" -o cacert -r -d "Custom CA certificate PEM"
complete -c hammer -n "__fish_use_subcommand" -o ok -r -d "Extra OK status codes"
complete -c hammer -n "__fish_use_subcommand" -o expect-body-contains -r -d "Require substring in response body"
complete -c hammer -n "__fish_use_subcommand" -o expect-body-not-contains -r -d "Forbid substring in response body"
complete -c hammer -n "__fish_use_subcommand" -o expect-json -r -d "JSON field assertion path=value"
complete -c hammer -n "__fish_use_subcommand" -o max-error-rate -r -d "SLO max error rate [0,1]"
complete -c hammer -n "__fish_use_subcommand" -o max-p50 -r -d "SLO max p50 latency"
complete -c hammer -n "__fish_use_subcommand" -o max-p95 -r -d "SLO max p95 latency"
complete -c hammer -n "__fish_use_subcommand" -o max-p99 -r -d "SLO max p99 latency"
complete -c hammer -n "__fish_use_subcommand" -o output -xa "text json" -d "Output format"
complete -c hammer -n "__fish_use_subcommand" -o json -d "Emit JSON report to stdout"
complete -c hammer -n "__fish_use_subcommand" -o json-out -r -d "Write JSON report to file"
complete -c hammer -n "__fish_use_subcommand" -o stats-addr -r -d "Live /stats and /metrics listen address"
complete -c hammer -n "__fish_use_subcommand" -o dry-run -d "Preview requests without sending traffic"
complete -c hammer -n "__fish_use_subcommand" -o quiet -d "Suppress progress logs"
complete -c hammer -n "__fish_use_subcommand" -o debug -d "Verbose per-request logging"
complete -c hammer -n "__fish_use_subcommand" -o version -d "Print version and exit"

# probe flags
complete -c hammer -n "__fish_seen_subcommand_from probe" -o url -r -d "Target URL"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o profile -r -d "Traffic profile JSON file"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o method -xa "GET POST PUT PATCH DELETE HEAD OPTIONS" -d "HTTP method"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o body -r -d "Request body or @file"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o content-type -xa "REST WWW application/json application/xml" -d "Content-Type hint or value"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o header -r -d "HTTP header 'Key: Value'"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o data -r -d "CSV data pool file"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o start-rps -r -d "Initial RPS"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o step-rps -r -d "RPS increment per step"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o max-rps -r -d "Maximum RPS ceiling"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o adaptive -d "Exponential doubling + binary search"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o precision -r -d "Adaptive convergence precision"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o step-duration -r -d "Measurement duration per step"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o warmup -r -d "Warmup duration"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o drain -r -d "Graceful drain timeout per step"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o timeout -r -d "Per-request HTTP timeout"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o slow -r -d "Slow response threshold"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o proxy -r -d "HTTP proxy URL"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o insecure -d "Skip TLS certificate verification"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o http1 -d "Force HTTP/1.1"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o disable-keepalive -d "Disable HTTP keep-alive"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o disable-compression -d "Disable automatic gzip decompression"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o no-trace -d "Disable per-request httptrace hooks"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o no-redirect -d "Do not follow 3xx redirects"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o cert -r -d "Client TLS certificate PEM"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o key -r -d "Client TLS private key PEM"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o cacert -r -d "Custom CA certificate PEM"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o max-concurrency -r -d "Cap in-flight requests"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o ok -r -d "Extra OK status codes"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o expect-body-contains -r -d "Require substring in response body"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o expect-body-not-contains -r -d "Forbid substring in response body"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o expect-json -r -d "JSON field assertion path=value"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o max-error-rate -r -d "SLO max error rate [0,1]"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o max-p50 -r -d "SLO max p50 latency"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o max-p95 -r -d "SLO max p95 latency"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o max-p99 -r -d "SLO max p99 latency"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o output -xa "text json" -d "Output format"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o json -d "Emit JSON report to stdout"
complete -c hammer -n "__fish_seen_subcommand_from probe" -o quiet -d "Suppress progress logs"

# compare flags
complete -c hammer -n "__fish_seen_subcommand_from compare" -o output -xa "text json markdown" -d "Output format"
complete -c hammer -n "__fish_seen_subcommand_from compare" -o json -d "Emit JSON report to stdout"
complete -c hammer -n "__fish_seen_subcommand_from compare" -o max-p50-regression -r -d "Max p50 regression percent"
complete -c hammer -n "__fish_seen_subcommand_from compare" -o max-p95-regression -r -d "Max p95 regression percent"
complete -c hammer -n "__fish_seen_subcommand_from compare" -o max-p99-regression -r -d "Max p99 regression percent"
complete -c hammer -n "__fish_seen_subcommand_from compare" -o max-rps-drop -r -d "Max achieved RPS drop percent"
complete -c hammer -n "__fish_seen_subcommand_from compare" -o max-error-delta -r -d "Max error_rate increase [0,1]"

# from-curl flags
complete -c hammer -n "__fish_seen_subcommand_from from-curl" -o format -xa "profile cmd" -d "Output format"
complete -c hammer -n "__fish_seen_subcommand_from from-curl" -o name -r -d "Optional Call Name label"
complete -c hammer -n "__fish_seen_subcommand_from from-curl" -o weight -r -d "Call weight"

# selftest flags
complete -c hammer -n "__fish_seen_subcommand_from selftest" -o output -xa "text json" -d "Output format"
complete -c hammer -n "__fish_seen_subcommand_from selftest" -o json -d "Emit JSON results to stdout"

# update flags
complete -c hammer -n "__fish_seen_subcommand_from update" -o check -d "Only check for newer version"
complete -c hammer -n "__fish_seen_subcommand_from update" -o version -r -d "Install specific release tag"
complete -c hammer -n "__fish_seen_subcommand_from update" -o y -d "Skip confirmation prompt"
complete -c hammer -n "__fish_seen_subcommand_from update" -o yes -d "Skip confirmation prompt"
complete -c hammer -n "__fish_seen_subcommand_from update" -o mirror -xa "auto github ghproxy" -d "Download mirror mode"
complete -c hammer -n "__fish_seen_subcommand_from update" -o output -xa "text json" -d "Output format for -check"
complete -c hammer -n "__fish_seen_subcommand_from update" -o json -d "Emit -check result as JSON"
`
