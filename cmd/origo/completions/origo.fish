# fish completion for origo: origo completion fish | source
# in ~/.config/fish/config.fish.

function __origo_complete
    # fish 4 names the tokens -x, earlier ones -o.
    set -l tokens (commandline -xpc 2>/dev/null; or commandline -opc)
    set -e tokens[1]
    set -l cur (commandline -ct)
    set -l out (origo __complete $tokens "$cur" 2>/dev/null)
    test (count $out) -gt 0; or return
    set -l directive $out[-1]
    set -e out[-1]
    printf '%s\n' $out
    switch $directive
        case ':dirs'
            __fish_complete_directories "$cur" ''
        case ':files'
            __fish_complete_path "$cur"
        case ':files *'
            __fish_complete_suffix (string replace ':files ' '.' -- $directive)
    end
end

complete -c origo -f -a '(__origo_complete)'
