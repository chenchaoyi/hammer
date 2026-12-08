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
  local main_flags="-url -profile -method -body -content-type -header -data -rps -duration -requests -n -warmup -ramp-up -stages -drain -max-concurrency -timeout -slow -proxy -insecure -http1 -disable-keepalive -disable-compression -no-trace -no-redirect -cert -key -cacert -ok -expect-body-contains -expect-body-not-contains -expect-json -max-error-rate -max-p50 -max-p95 -max-p99 -output -json-out -stats-addr -dry-run -quiet -debug -version -h"

  if [[ ${COMP_CWORD} -eq 1 && ${cur} != -* ]]; then
    COMPREPLY=( $(compgen -W "${subcmds}" -- "${cur}") )
    return 0
  fi

  case "${subcmd}" in
    compare)
      COMPREPLY=( $(compgen -W "-output -json -max-p50-regression -max-p95-regression -max-p99-regression -max-rps-drop -max-error-delta -h" -- "${cur}") )
      return 0
      ;;
    probe)
      COMPREPLY=( $(compgen -W "-url -profile -method -body -content-type -header -data -start-rps -step-rps -max-rps -adaptive -precision -step-duration -warmup -drain -timeout -max-concurrency -disable-compression -no-trace -ok -expect-body-contains -expect-body-not-contains -expect-json -max-error-rate -max-p50 -max-p95 -max-p99 -output -json -quiet -h" -- "${cur}") )
      return 0
      ;;
    from-curl)
      COMPREPLY=( $(compgen -W "-format -name -weight -h" -- "${cur}") )
      return 0
      ;;
    selftest)
      COMPREPLY=( $(compgen -W "-output -json -h" -- "${cur}") )
      return 0
      ;;
    update)
      COMPREPLY=( $(compgen -W "-check -version -y -yes -mirror -output -json -h" -- "${cur}") )
      return 0
      ;;
    completion)
      COMPREPLY=( $(compgen -W "bash zsh fish" -- "${cur}") )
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
        '-start-rps[starting RPS]:rps:' \
        '-step-rps[RPS increment per step]:rps:' \
        '-max-rps[maximum RPS ceiling]:rps:' \
        '-adaptive[exponential doubling + binary search mode]' \
        '-precision[adaptive convergence precision]:rps:' \
        '-step-duration[duration per step]:duration:' \
        '*-expect-json[JSON field assertion path=value]:expr:' \
        '-max-error-rate[SLO max error rate]:fraction:' \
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
      _arguments '-check[check only]' '-version[target tag]:tag:' '-y[skip prompt]' '-mirror[mirror mode]:mode:(auto github ghproxy)' '-json[JSON check output]'
      return
      ;;
  esac

  _arguments \
    '-url[single target URL]:url:' \
    '-profile[traffic profile JSON file]:file:_files -g "*.json"' \
    '-method[HTTP method]:method:(GET POST PUT PATCH DELETE HEAD)' \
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
complete -c hammer -f -n "__fish_seen_subcommand_from completion" -a "bash zsh fish"
complete -c hammer -o url -d "Single target URL"
complete -c hammer -o profile -r -d "Traffic profile JSON file"
complete -c hammer -o rps -d "Target requests per second"
complete -c hammer -o duration -d "Measurement duration"
complete -c hammer -o requests -d "Stop after N requests"
complete -c hammer -o n -d "Shorthand for -requests"
complete -c hammer -o warmup -d "Warmup duration"
complete -c hammer -o ramp-up -d "Linear ramp-up duration"
complete -c hammer -o stages -d "Staged schedule rps:dur,..."
complete -c hammer -o drain -d "Graceful drain timeout"
complete -c hammer -o output -xa "text json" -d "Output format"
complete -c hammer -o dry-run -d "Preview requests without sending traffic"
complete -c hammer -o disable-compression -d "Disable automatic gzip decompression"
complete -c hammer -o no-trace -d "Disable per-request httptrace hooks"
complete -c hammer -o quiet -d "Suppress progress logs"
`
