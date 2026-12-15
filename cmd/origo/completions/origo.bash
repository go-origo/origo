# bash completion for origo: eval "$(origo completion bash)" in ~/.bashrc.
# It works on bash 3.2 (macOS) without the bash-completion package.

# Bash before 4 has no compopt: origo is then registered with -o nospace and
# _origo adds the space after a finished word, and the / after a directory.
if type compopt >/dev/null 2>&1; then
    _origo_compopt=1
else
    _origo_compopt=
fi

_origo() {
    local line=${COMP_LINE:0:COMP_POINT}
    local -a words
    local IFS=$' \t\n'
    read -r -a words <<< "$line"
    local cur=""
    if [[ -n $line && $line != *[[:space:]] && ${#words[@]} -gt 0 ]]; then
        cur=${words[${#words[@]}-1]}
        unset "words[$((${#words[@]} - 1))]"
    fi

    local out
    out=$(origo __complete "${words[@]:1}" "$cur" 2>/dev/null) || return 0
    local directive=${out##*$'\n'}
    if [[ $out == *$'\n'* ]]; then
        out=${out%$'\n'*}
    else
        out=""
    fi

    # bash replaces only what follows the last : or = of COMP_WORDBREAKS in the
    # word, so the candidates lose what comes before it.
    local breaks="" strip=""
    [[ $COMP_WORDBREAKS == *=* ]] && breaks+="="
    [[ $COMP_WORDBREAKS == *:* ]] && breaks+=":"
    if [[ -n $breaks ]]; then
        local tail=${cur##*[$breaks]}
        strip=${cur%"$tail"}
    fi

    local space=" "
    if [[ $directive == :nospace ]]; then
        space=""
        [[ -n $_origo_compopt ]] && compopt -o nospace
    fi
    [[ -n $_origo_compopt ]] && space=""

    COMPREPLY=()
    local cand
    while IFS= read -r cand; do
        [[ -n $cand ]] || continue
        cand=${cand%%$'\t'*}
        COMPREPLY+=("${cand#"$strip"}$space")
    done <<< "$out"

    case $directive in
    :dirs | :files*)
        [[ -n $_origo_compopt ]] && compopt -o filenames
        local ext=${directive#:files} pattern=""
        ext=${ext# }
        [[ $directive == :files* ]] && pattern="!*"
        [[ -n $ext ]] && pattern="!*.$ext"
        while IFS= read -r cand; do
            [[ -n $cand ]] || continue
            [[ -n $_origo_compopt ]] || cand+="/"
            COMPREPLY+=("$cand")
        done < <(compgen -d -- "$cur")
        if [[ -n $pattern ]]; then
            while IFS= read -r cand; do
                [[ -n $cand && ! -d $cand ]] || continue
                COMPREPLY+=("$cand$space")
            done < <(compgen -f -X "$pattern" -- "$cur")
        fi
        ;;
    esac
    return 0
}

if [[ -n $_origo_compopt ]]; then
    complete -F _origo origo
else
    complete -o nospace -F _origo origo
fi
