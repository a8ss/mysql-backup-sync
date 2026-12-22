"""Check checksums, archive members and cross-build targets before distribution."""
from datetime import datetime
import hashlib
import re
from pathlib import Path
import subprocess
import tarfile
import tempfile

dist = Path("dist")
name = "mysql-backup-sync"
host = tuple(subprocess.check_output(["go", "env", "GOOS", "GOARCH"], text=True).split())
expected = {(os, arch) for os in ("darwin", "linux") for arch in ("arm64", "amd64")}
documents = {"README.md", "CHANGELOG.md", "LICENSE", "THIRD_PARTY_NOTICES.md"}
files = {name} | documents
commit = (dist / "build-info.txt").read_text().splitlines()[0].removeprefix("commit ")
if not re.fullmatch("[0-9a-f]{40}", commit):
    raise SystemExit("构建提交格式无效")
checks = {}
for line in (dist / "SHA256SUMS").read_text().splitlines():
    digest, filename = line.split()
    checks[filename] = digest

archives = list(dist.glob("*.tar.gz"))
if set(checks) != {p.name for p in archives} or len(archives) != 4:
    raise SystemExit("校验清单不匹配")
for path in archives:
    if hashlib.sha256(path.read_bytes()).hexdigest() != checks[path.name]:
        raise SystemExit("SHA256 不匹配 " + path.name)
    version, system, arch = path.name.removeprefix(name + "_").removesuffix(".tar.gz").rsplit("_", 2)
    target = system, arch
    if not path.name.startswith(name + "_") or not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+(?:[-.][0-9a-zA-Z]+)*", version):
        raise SystemExit("候选版本格式无效")
    if target not in expected:
        raise SystemExit("目标重复或缺失 " + path.name)
    expected.remove(target)
    with tarfile.open(path) as archive, tempfile.TemporaryDirectory() as tmp:
        members = archive.getmembers()
        if len(members) != len(files) or set(archive.getnames()) != files or not all(m.isfile() for m in members):
            raise SystemExit("压缩包包含非预期文件 " + path.name)
        for doc in documents:
            if not archive.getmember(doc).size or archive.extractfile(doc).read() != Path(doc).read_bytes():
                raise SystemExit(f"{path.name} 中的 {doc} 为空或与源文件不一致")
        if not archive.getmember(name).mode & 0o111:
            raise SystemExit("二进制缺少执行权限")
        binary = Path(tmp) / name
        binary.write_bytes(archive.extractfile(name).read())
        info = subprocess.check_output(["go", "version", "-m", binary], text=True)
        if "GOOS=" + target[0] not in info or "GOARCH=" + target[1] not in info:
            raise SystemExit("二进制目标不匹配")
        if target == host:
            binary.chmod(0o700)
            help_text = subprocess.check_output([binary, "--help"], text=True)
            if name not in help_text:
                raise SystemExit("本机帮助输出不符合预期")
            output = subprocess.check_output([binary, "--version"], env={}, text=True).strip()
            match = re.fullmatch(re.escape(f"{name} {version} commit={commit} built=")
                                 + r"(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ) " + system + "/" + arch, output)
            if not match:
                raise SystemExit("本机版本、提交、构建时间或平台不符")
            datetime.strptime(match[1], "%Y-%m-%dT%H:%M:%SZ")
            print(output)
        else:
            print("仅静态检查，未运行", system, arch)
        print("OK", path.name)
