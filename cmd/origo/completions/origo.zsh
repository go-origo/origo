#compdef origo
# zsh completion for origo: source <(origo completion zsh) in ~/.zshrc, after
# compinit.

_origo() {
    local out directive line value desc ret=1
    local -a lines described opts
    out=$(origo __complete "${(@)words[2,CURRENT]}" 2>/dev/null) || return 1
    lines=("${(@f)out}")
    directive=${lines[-1]}
    lines=("${(@)lines[1,-2]}")
    for line in "${lines[@]}"; do
        [[ -n $line ]] || continue
        value=${line%%$'\t'*}
        desc=""
        [[ $line == *$'\t'* ]] && desc=${line#*$'\t'}
        described+=("${value//:/\\:}${desc:+:$desc}")
    done
    [[ $directive == :nospace ]] && opts=(-S '')
    if (( ${#described} )); then
        _describe -t origo 'origo' described "${opts[@]}" && ret=0
    fi
    case $directive in
    :dirs) _path_files -/ && ret=0 ;;
    :files) _files && ret=0 ;;
    ':files '*) _files -g "*.${directive#:files }" && ret=0 ;;
    esac
    return ret
}

if [[ ${zsh_eval_context[-1]} == loadautofunc ]]; then
    _origo "$@"
else
    compdef _origo origo
fi
