package cli

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/podctl/podctl/internal/config"
)

const bashCompletionScript = `# Bash completion for podctl.
# Install to /etc/bash_completion.d/podctl or source from ~/.bashrc.

_podctl_complete_dynamic() {
  local -a global_args=()
  local i=1
  while [[ $i -lt $COMP_CWORD ]]; do
    case "${COMP_WORDS[$i]}" in
      --config|--repo|--state-dir|--vars)
        if [[ $((i + 1)) -lt $COMP_CWORD ]]; then
          global_args+=("${COMP_WORDS[$i]}" "${COMP_WORDS[$((i + 1))]}")
          i=$((i + 2))
          continue
        fi
        ;;
      --config=*|--repo=*|--state-dir=*|--vars=*)
        global_args+=("${COMP_WORDS[$i]}")
        ;;
      -*)
        ;;
      *)
        break
        ;;
    esac
    i=$((i + 1))
  done

  "${COMP_WORDS[0]}" "${global_args[@]}" __complete "$@" 2>/dev/null
}

_podctl_completions() {
  local cur="${COMP_WORDS[COMP_CWORD]}"
  local prev=""
  if [[ $COMP_CWORD -gt 0 ]]; then
    prev="${COMP_WORDS[COMP_CWORD-1]}"
  fi

  local global_flags="--config --repo --state-dir --vars --json --help -h"
  local commands="apply diff remove sync self-build ps status logs start stop restart exec inspect stats top port cp healthcheck container secret volume image images network pod system update doctor completion version help"

  # Locate subcommand and collect positional words after it.
  local cmd=""
  local cmd_idx=0
  local i=1
  while [[ $i -lt $COMP_CWORD ]]; do
    case "${COMP_WORDS[$i]}" in
      --config|--repo|--state-dir|--vars)
        i=$((i + 2))
        continue
        ;;
      --config=*|--repo=*|--state-dir=*|--vars=*|--json)
        i=$((i + 1))
        continue
        ;;
      -*)
        i=$((i + 1))
        continue
        ;;
      *)
        cmd="${COMP_WORDS[$i]}"
        cmd_idx=$i
        break
        ;;
    esac
  done

  # Complete values for global flags that take paths.
  if [[ -z "$cmd" ]]; then
    case "$prev" in
      --config|--vars)
        mapfile -t COMPREPLY < <(compgen -f -- "$cur")
        return 0
        ;;
      --repo|--state-dir)
        mapfile -t COMPREPLY < <(compgen -d -- "$cur")
        return 0
        ;;
    esac
    if [[ "$cur" == -* ]]; then
      mapfile -t COMPREPLY < <(compgen -W "$global_flags" -- "$cur")
    else
      mapfile -t COMPREPLY < <(compgen -W "$commands" -- "$cur")
    fi
    return 0
  fi

  # Collect non-flag positional arguments after the subcommand.
  local -a pos=()
  local after_dashdash=0
  i=$((cmd_idx + 1))
  while [[ $i -lt $COMP_CWORD ]]; do
    local w="${COMP_WORDS[$i]}"
    if [[ $after_dashdash -eq 1 ]]; then
      i=$((i + 1))
      continue
    fi
    if [[ "$w" == "--" ]]; then
      after_dashdash=1
      i=$((i + 1))
      continue
    fi
    case "$cmd:$w" in
      apply:--update-mode|diff:--update-mode|sync:--branch|logs:-n|logs:--since|exec:-u|exec:--user|container:-s|container:--signal|system:--since|system:--until|update:--min-age-days|update:--pull-timeout|update:--build-timeout)
        i=$((i + 2))
        continue
        ;;
    esac
    if [[ "$w" == -* ]]; then
      i=$((i + 1))
      continue
    fi
    pos+=("$w")
    i=$((i + 1))
  done

  if [[ $after_dashdash -eq 1 ]]; then
    return 0
  fi

  local stacks=""
  case "$cmd" in
    apply|diff)
      if [[ "$prev" == "--update-mode" ]]; then
        mapfile -t COMPREPLY < <(compgen -W "delayed podman none" -- "$cur")
        return 0
      fi
      if [[ "$cur" == -* ]]; then
        mapfile -t COMPREPLY < <(compgen -W "--no-start --dry-run --rootful --update-mode --help" -- "$cur")
        return 0
      fi
      stacks="$(_podctl_complete_dynamic stacks)"
      mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      ;;
    remove)
      if [[ "$cur" == -* ]]; then
        mapfile -t COMPREPLY < <(compgen -W "--purge-user --help" -- "$cur")
        return 0
      fi
      if [[ ${#pos[@]} -eq 0 ]]; then
        stacks="$(_podctl_complete_dynamic stacks)"
        mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      fi
      ;;
    sync)
      if [[ "$prev" == "--branch" ]]; then
        return 0
      fi
      if [[ "$cur" == -* ]]; then
        mapfile -t COMPREPLY < <(compgen -W "--branch --allow-dirty --skip-tests --rootful --help" -- "$cur")
        return 0
      fi
      stacks="$(_podctl_complete_dynamic stacks)"
      mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      ;;
    self-build)
      if [[ "$cur" == -* ]]; then
        mapfile -t COMPREPLY < <(compgen -W "--skip-tests --help" -- "$cur")
      fi
      ;;
    ps|status)
      if [[ "$cur" == -* ]]; then
        mapfile -t COMPREPLY < <(compgen -W "--help" -- "$cur")
        return 0
      fi
      stacks="$(_podctl_complete_dynamic stacks)"
      mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      ;;
    start|stop|restart)
      if [[ "$cur" == -* ]]; then
        mapfile -t COMPREPLY < <(compgen -W "--help" -- "$cur")
        return 0
      fi
      stacks="$(_podctl_complete_dynamic stacks)"
      mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      ;;
    logs)
      if [[ "$prev" == "-n" || "$prev" == "--since" ]]; then
        return 0
      fi
      if [[ "$cur" == -* ]]; then
        mapfile -t COMPREPLY < <(compgen -W "-f -n --since --help" -- "$cur")
        return 0
      fi
      if [[ ${#pos[@]} -eq 0 ]]; then
        stacks="$(_podctl_complete_dynamic stacks)"
        mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      elif [[ ${#pos[@]} -eq 1 ]]; then
        local svcs=""
        svcs="$(_podctl_complete_dynamic services "${pos[0]}")"
        mapfile -t COMPREPLY < <(compgen -W "$svcs" -- "$cur")
      fi
      ;;
    exec)
      if [[ "$prev" == "-u" || "$prev" == "--user" ]]; then
        return 0
      fi
      if [[ "$cur" == -* ]]; then
        mapfile -t COMPREPLY < <(compgen -W "-u --user --help" -- "$cur")
        return 0
      fi
      if [[ ${#pos[@]} -eq 0 ]]; then
        stacks="$(_podctl_complete_dynamic stacks)"
        mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      elif [[ ${#pos[@]} -eq 1 ]]; then
        local ctrs=""
        ctrs="$(_podctl_complete_dynamic containers "${pos[0]}")"
        mapfile -t COMPREPLY < <(compgen -W "$ctrs" -- "$cur")
      fi
      ;;
    secret)
      if [[ "$cur" == -* ]]; then
        if [[ "${pos[0]:-}" == "inspect" ]]; then
          mapfile -t COMPREPLY < <(compgen -W "--showsecret --help" -- "$cur")
        elif [[ "${pos[0]:-}" == "list" || "${pos[0]:-}" == "ls" ]]; then
          mapfile -t COMPREPLY < <(compgen -W "-a --all --help" -- "$cur")
        else
          mapfile -t COMPREPLY < <(compgen -W "--help" -- "$cur")
        fi
        return 0
      fi
      if [[ ${#pos[@]} -eq 0 ]]; then
        mapfile -t COMPREPLY < <(compgen -W "list inspect set rm" -- "$cur")
      elif [[ ${#pos[@]} -eq 1 ]]; then
        stacks="$(_podctl_complete_dynamic stacks)"
        mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      elif [[ ( "${pos[0]}" == "rm" && ${#pos[@]} -ge 2 ) || ( ( "${pos[0]}" == "set" || "${pos[0]}" == "inspect" ) && ${#pos[@]} -eq 2 ) ]]; then
        local secrets=""
        secrets="$(_podctl_complete_dynamic secrets "${pos[1]}")"
        mapfile -t COMPREPLY < <(compgen -W "$secrets" -- "$cur")
      fi
      ;;
    volume)
      if [[ "$cur" == -* ]]; then
        case "${pos[0]:-}" in
          rm|prune)
            mapfile -t COMPREPLY < <(compgen -W "-f --force --help" -- "$cur")
            ;;
          *)
            mapfile -t COMPREPLY < <(compgen -W "--help" -- "$cur")
            ;;
        esac
        return 0
      fi
      if [[ ${#pos[@]} -eq 0 ]]; then
        mapfile -t COMPREPLY < <(compgen -W "ls inspect create rm prune export import" -- "$cur")
      elif [[ "${pos[0]}" == "ls" || "${pos[0]}" == "list" || "${pos[0]}" == "prune" ]]; then
        stacks="$(_podctl_complete_dynamic stacks)"
        mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      elif [[ ${#pos[@]} -eq 1 ]]; then
        stacks="$(_podctl_complete_dynamic stacks)"
        mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      elif [[ ( ( "${pos[0]}" == "inspect" || "${pos[0]}" == "rm" ) && ${#pos[@]} -ge 2 ) || ( ( "${pos[0]}" == "export" || "${pos[0]}" == "import" ) && ${#pos[@]} -eq 2 ) ]]; then
        local vols=""
        vols="$(_podctl_complete_dynamic volumes "${pos[1]}")"
        mapfile -t COMPREPLY < <(compgen -W "$vols" -- "$cur")
      elif [[ ${#pos[@]} -eq 3 && ( "${pos[0]}" == "export" || "${pos[0]}" == "import" ) ]]; then
        mapfile -t COMPREPLY < <(compgen -f -- "$cur")
      fi
      ;;
    image)
      if [[ "$cur" == -* ]]; then
        case "${pos[0]:-}" in
          prune)
            mapfile -t COMPREPLY < <(compgen -W "-a --all -f --force --help" -- "$cur")
            ;;
          rm|rmi)
            mapfile -t COMPREPLY < <(compgen -W "-f --force --help" -- "$cur")
            ;;
          *)
            mapfile -t COMPREPLY < <(compgen -W "--help" -- "$cur")
            ;;
        esac
        return 0
      fi
      if [[ ${#pos[@]} -eq 0 ]]; then
        mapfile -t COMPREPLY < <(compgen -W "ls inspect rm history pull tag save load prune" -- "$cur")
      elif [[ "${pos[0]}" == "ls" || "${pos[0]}" == "list" || "${pos[0]}" == "prune" || ${#pos[@]} -eq 1 ]]; then
        stacks="$(_podctl_complete_dynamic stacks)"
        mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      elif [[ ( "${pos[0]}" == "load" && ${#pos[@]} -eq 2 ) || ( "${pos[0]}" == "save" && ${#pos[@]} -eq 3 ) ]]; then
        mapfile -t COMPREPLY < <(compgen -f -- "$cur")
      fi
      ;;
    images)
      if [[ "$cur" == -* ]]; then
        mapfile -t COMPREPLY < <(compgen -W "--help" -- "$cur")
        return 0
      fi
      stacks="$(_podctl_complete_dynamic stacks)"
      mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      ;;
    network)
      if [[ "$cur" == -* ]]; then
        if [[ "${pos[0]:-}" == "prune" ]]; then
          mapfile -t COMPREPLY < <(compgen -W "-f --force --help" -- "$cur")
        else
          mapfile -t COMPREPLY < <(compgen -W "--help" -- "$cur")
        fi
        return 0
      fi
      if [[ ${#pos[@]} -eq 0 ]]; then
        mapfile -t COMPREPLY < <(compgen -W "ls inspect prune" -- "$cur")
      elif [[ "${pos[0]}" == "ls" || "${pos[0]}" == "list" || "${pos[0]}" == "prune" || ${#pos[@]} -eq 1 ]]; then
        stacks="$(_podctl_complete_dynamic stacks)"
        mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      fi
      ;;
    pod)
      if [[ "$cur" == -* ]]; then
        if [[ "${pos[0]:-}" == "stats" ]]; then
          mapfile -t COMPREPLY < <(compgen -W "--no-stream --help" -- "$cur")
        else
          mapfile -t COMPREPLY < <(compgen -W "--help" -- "$cur")
        fi
        return 0
      fi
      if [[ ${#pos[@]} -eq 0 ]]; then
        mapfile -t COMPREPLY < <(compgen -W "ps inspect stats top" -- "$cur")
      elif [[ "${pos[0]}" == "ps" || "${pos[0]}" == "ls" || "${pos[0]}" == "stats" || ${#pos[@]} -eq 1 ]]; then
        stacks="$(_podctl_complete_dynamic stacks)"
        mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      fi
      ;;
    system)
      if [[ "$prev" == "--since" || "$prev" == "--until" ]]; then
        return 0
      fi
      if [[ "$cur" == -* ]]; then
        case "${pos[0]:-}" in
          prune)
            mapfile -t COMPREPLY < <(compgen -W "-a --all --volumes -f --force --help" -- "$cur")
            ;;
          events)
            mapfile -t COMPREPLY < <(compgen -W "--since --until --help" -- "$cur")
            ;;
          *)
            mapfile -t COMPREPLY < <(compgen -W "--help" -- "$cur")
            ;;
        esac
        return 0
      fi
      if [[ ${#pos[@]} -eq 0 ]]; then
        mapfile -t COMPREPLY < <(compgen -W "df prune info events" -- "$cur")
      else
        stacks="$(_podctl_complete_dynamic stacks)"
        mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      fi
      ;;
    inspect)
      if [[ "$cur" == -* ]]; then
        mapfile -t COMPREPLY < <(compgen -W "--help" -- "$cur")
        return 0
      fi
      if [[ ${#pos[@]} -eq 0 ]]; then
        stacks="$(_podctl_complete_dynamic stacks)"
        mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      elif [[ ${#pos[@]} -ge 1 ]]; then
        local ctrs=""
        ctrs="$(_podctl_complete_dynamic containers "${pos[0]}")"
        mapfile -t COMPREPLY < <(compgen -W "$ctrs" -- "$cur")
      fi
      ;;
    top|port)
      if [[ "$cur" == -* ]]; then
        mapfile -t COMPREPLY < <(compgen -W "--help" -- "$cur")
        return 0
      fi
      if [[ ${#pos[@]} -eq 0 ]]; then
        stacks="$(_podctl_complete_dynamic stacks)"
        mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      elif [[ ${#pos[@]} -eq 1 ]]; then
        local ctrs=""
        ctrs="$(_podctl_complete_dynamic containers "${pos[0]}")"
        mapfile -t COMPREPLY < <(compgen -W "$ctrs" -- "$cur")
      fi
      ;;
    stats)
      if [[ "$cur" == -* ]]; then
        mapfile -t COMPREPLY < <(compgen -W "--no-stream --help" -- "$cur")
        return 0
      fi
      stacks="$(_podctl_complete_dynamic stacks)"
      mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      ;;
    cp)
      if [[ "$cur" == -* ]]; then
        mapfile -t COMPREPLY < <(compgen -W "--help" -- "$cur")
        return 0
      fi
      if [[ ${#pos[@]} -eq 0 ]]; then
        stacks="$(_podctl_complete_dynamic stacks)"
        mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      else
        mapfile -t COMPREPLY < <(compgen -f -- "$cur")
      fi
      ;;
    healthcheck)
      if [[ "$cur" == -* ]]; then
        mapfile -t COMPREPLY < <(compgen -W "--help" -- "$cur")
        return 0
      fi
      if [[ ${#pos[@]} -eq 0 ]]; then
        mapfile -t COMPREPLY < <(compgen -W "run" -- "$cur")
      elif [[ ${#pos[@]} -eq 1 ]]; then
        stacks="$(_podctl_complete_dynamic stacks)"
        mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      elif [[ ${#pos[@]} -eq 2 ]]; then
        local ctrs=""
        ctrs="$(_podctl_complete_dynamic containers "${pos[1]}")"
        mapfile -t COMPREPLY < <(compgen -W "$ctrs" -- "$cur")
      fi
      ;;
    container)
      if [[ "$prev" == "-s" || "$prev" == "--signal" ]]; then
        return 0
      fi
      if [[ "$cur" == -* ]]; then
        case "${pos[0]:-}" in
          kill)
            mapfile -t COMPREPLY < <(compgen -W "-s --signal --help" -- "$cur")
            ;;
          stats)
            mapfile -t COMPREPLY < <(compgen -W "--no-stream --help" -- "$cur")
            ;;
          *)
            mapfile -t COMPREPLY < <(compgen -W "--help" -- "$cur")
            ;;
        esac
        return 0
      fi
      if [[ ${#pos[@]} -eq 0 ]]; then
        mapfile -t COMPREPLY < <(compgen -W "inspect stats top port cp diff healthcheck start stop restart kill pause unpause" -- "$cur")
      elif [[ ${#pos[@]} -eq 1 ]]; then
        if [[ "${pos[0]}" == "healthcheck" ]]; then
          mapfile -t COMPREPLY < <(compgen -W "run" -- "$cur")
        else
          stacks="$(_podctl_complete_dynamic stacks)"
          mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
        fi
      elif [[ ${#pos[@]} -ge 2 ]]; then
        if [[ "${pos[0]}" == "stats" ]]; then
          stacks="$(_podctl_complete_dynamic stacks)"
          mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
        elif [[ "${pos[0]}" == "healthcheck" && ${#pos[@]} -eq 2 ]]; then
          stacks="$(_podctl_complete_dynamic stacks)"
          mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
        elif [[ "${pos[0]}" == "healthcheck" && ${#pos[@]} -eq 3 ]]; then
          local ctrs=""
          ctrs="$(_podctl_complete_dynamic containers "${pos[2]}")"
          mapfile -t COMPREPLY < <(compgen -W "$ctrs" -- "$cur")
        elif [[ "${pos[0]}" == "cp" ]]; then
          mapfile -t COMPREPLY < <(compgen -f -- "$cur")
        elif [[ "${pos[0]}" == "top" || "${pos[0]}" == "port" ]]; then
          if [[ ${#pos[@]} -eq 2 ]]; then
            local ctrs=""
            ctrs="$(_podctl_complete_dynamic containers "${pos[1]}")"
            mapfile -t COMPREPLY < <(compgen -W "$ctrs" -- "$cur")
          fi
        else
          local ctrs=""
          ctrs="$(_podctl_complete_dynamic containers "${pos[1]}")"
          mapfile -t COMPREPLY < <(compgen -W "$ctrs" -- "$cur")
        fi
      fi
      ;;
    update)
      if [[ "$prev" == "--min-age-days" || "$prev" == "--pull-timeout" || "$prev" == "--build-timeout" ]]; then
        return 0
      fi
      if [[ "$cur" == -* ]]; then
        mapfile -t COMPREPLY < <(compgen -W "--min-age-days --pull-timeout --build-timeout --force --help" -- "$cur")
        return 0
      fi
      if [[ ${#pos[@]} -eq 0 ]]; then
        mapfile -t COMPREPLY < <(compgen -W "check run" -- "$cur")
      else
        stacks="$(_podctl_complete_dynamic stacks)"
        mapfile -t COMPREPLY < <(compgen -W "$stacks" -- "$cur")
      fi
      ;;
    completion)
      if [[ "$cur" == -* ]]; then
        mapfile -t COMPREPLY < <(compgen -W "--help" -- "$cur")
        return 0
      fi
      if [[ ${#pos[@]} -eq 0 ]]; then
        mapfile -t COMPREPLY < <(compgen -W "bash" -- "$cur")
      fi
      ;;
    doctor|version|help)
      if [[ "$cur" == -* ]]; then
        mapfile -t COMPREPLY < <(compgen -W "--help" -- "$cur")
      fi
      ;;
  esac
  return 0
}

complete -F _podctl_completions podctl
`

func (a *App) runCompletionCmd(args []string) error {
	fs := a.newFlagSet("completion", "podctl completion bash")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: podctl completion bash")
	}
	if fs.Arg(0) != "bash" {
		return fmt.Errorf("unsupported shell %q (supported: bash)", fs.Arg(0))
	}
	_, err := fmt.Fprint(a.Stdout, bashCompletionScript)
	return err
}

func (a *App) runDynamicCompleteCmd(args []string, hostCfg config.HostConfig) error {
	if len(args) == 0 {
		return nil
	}
	stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
	if err != nil {
		// Fail silently so shell tab completion never disrupts the user's prompt.
		return nil
	}

	var items []string
	switch args[0] {
	case "stacks":
		for name := range stacks {
			items = append(items, name)
		}
	case "containers":
		if len(args) < 2 {
			return nil
		}
		st, ok := stacks[args[1]]
		if !ok {
			return nil
		}
		items = stackContainerNames(st)
	case "services":
		if len(args) < 2 {
			return nil
		}
		st, ok := stacks[args[1]]
		if !ok {
			return nil
		}
		items = stackServiceNames(st)
	case "secrets":
		if len(args) < 2 {
			return nil
		}
		st, ok := stacks[args[1]]
		if !ok {
			return nil
		}
		for _, sec := range st.Secrets {
			items = append(items, sec.Name)
		}
	case "volumes":
		if len(args) < 2 {
			return nil
		}
		st, ok := stacks[args[1]]
		if !ok {
			return nil
		}
		items = st.DeclaredVolumes()
	default:
		return nil
	}

	sort.Strings(items)
	for _, item := range items {
		if _, err := fmt.Fprintln(a.Stdout, item); err != nil {
			return err
		}
	}
	return nil
}

func stackServiceNames(st *config.Stack) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, u := range st.Units {
		trimmed := strings.TrimSuffix(u, ".tmpl")
		if !strings.HasSuffix(trimmed, ".container") {
			continue
		}
		name := strings.TrimSuffix(trimmed, ".container")
		if _, exists := seen[name]; !exists {
			seen[name] = struct{}{}
			out = append(out, name)
		}
	}
	return out
}

func stackContainerNames(st *config.Stack) []string {
	declared := st.DeclaredContainers()
	out := make([]string, 0, len(declared))
	for _, c := range declared {
		out = append(out, c.Name)
	}
	return out
}
