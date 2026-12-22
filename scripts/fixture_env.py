"""Keep fixture child processes independent of user service configuration."""
import os


def clean_environment():
    # Preserve the local toolchain and active local Docker context.
    keep = {"HOME", "USER", "LANG", "PATH", "TMPDIR", "LC_ALL", "GOCACHE",
            "GOMODCACHE", "GOPATH", "GOROOT", "VIRTUAL_ENV", "XDG_RUNTIME_DIR"}
    return {k: v for k, v in os.environ.items() if k in keep}
