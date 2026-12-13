package runner

import (
	"fmt"

	"github.com/an-lee/gh-sr/internal/host"
	"github.com/an-lee/gh-sr/internal/hostshell"
)

const privateLoopbackPath = "/hooks/private-loopback.sh"

// CheckPrivateLoopback runs the same wrapper as a workflow, as the runner
// account, so an installed bwrap with disabled namespaces still fails.
func CheckPrivateLoopback(h *host.Host) error {
	if h.OS != "linux" {
		return fmt.Errorf("private_loopback requires a Linux host")
	}
	_, err := h.Run("command -v bwrap >/dev/null && sh -c " +
		hostshell.PosixSingleQuote(privateLoopbackContent) + " gh-sr /bin/true")
	if err != nil {
		return fmt.Errorf("private loopback requires Bubblewrap (bwrap) and permission to create user/network namespaces: %w", err)
	}
	return nil
}

func ensurePrivateLoopback(h *host.Host) error {
	if h.OS != "linux" {
		return CheckPrivateLoopback(h)
	}
	script := `if ! command -v bwrap >/dev/null 2>&1; then
` + sudoPrelude() + `
  if command -v pacman >/dev/null 2>&1; then
    $SUDO pacman -S --needed --noconfirm bubblewrap
  elif command -v apt-get >/dev/null 2>&1; then
    $SUDO apt-get update && $SUDO apt-get install -y bubblewrap
  elif command -v yum >/dev/null 2>&1; then
    $SUDO yum install -y bubblewrap
  elif command -v apk >/dev/null 2>&1; then
    $SUDO apk add bubblewrap
  else
    echo "install Bubblewrap (bwrap) with the host package manager" >&2
    exit 1
  fi
fi`
	if _, err := h.Run(script); err != nil {
		return fmt.Errorf("installing Bubblewrap (bwrap) for private_loopback: %w", err)
	}
	return CheckPrivateLoopback(h)
}

func privateLoopbackEnv(dir string) string {
	return "GH_SR_PRIVATE_LOOPBACK=" + dir + privateLoopbackPath
}

func deployPrivateLoopback(h *host.Host, dir string) error {
	wrapper := dir + privateLoopbackPath
	if err := hostshell.WriteRemoteBytes(h, wrapper, []byte(privateLoopbackContent)); err != nil {
		return fmt.Errorf("deploying private loopback wrapper at %s: %w", wrapper, err)
	}
	if _, err := h.Run("chmod +x " + hostshell.PosixSingleQuote(wrapper)); err != nil {
		return fmt.Errorf("making private loopback wrapper executable at %s: %w", wrapper, err)
	}
	return nil
}

func configureExistingPrivateLoopback(h *host.Host, dir string) error {
	if err := deployPrivateLoopback(h, dir); err != nil {
		return err
	}
	// Add just our setting; pools may have other runner-local environment values.
	script := fmt.Sprintf(`set -e
env_file=%s
tmp=$(mktemp "$env_file.XXXXXX")
trap 'rm -f "$tmp"' EXIT
if [ -f "$env_file" ]; then
  awk '!/^GH_SR_PRIVATE_LOOPBACK=/' "$env_file" > "$tmp"
fi
printf '%%s\n' %s >> "$tmp"
mv -f "$tmp" "$env_file"`,
		hostshell.PosixSingleQuote(dir+"/.env"), hostshell.PosixSingleQuote(privateLoopbackEnv(dir)))
	if _, err := h.Run(script); err != nil {
		return fmt.Errorf("setting private loopback in %s/.env: %w", dir, err)
	}
	return nil
}
