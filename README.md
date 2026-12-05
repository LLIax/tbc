# TeraBox CLI (tbc)

![tbc_logo](https://repository-images.githubusercontent.com/963345828/78ea40a2-977c-4de4-b24d-74d9f3cef4c6)

A simple and powerful command-line client for TeraBox, written in Go.
It supports `ls`-like file listing, memory-efficient split upload/download, and an interactive mode (REPL).

This is a fork of [sha5010/tbc](https://github.com/sha5010/tbc) that adds recursive
directory downloads and resumable downloads with automatic retries.

## ✨ Features

- **Unix-like Experience**: Familiar commands like `ls`, `cp`, `mv`, `rm`.
- **Rich Display**: `ls` command supports ANSI colors and grid display, automatically adjusting to terminal width.
- **Memory Efficient**: Implements streaming processing to minimize memory usage even during large file uploads/downloads.
- **Directory Downloads**: `get` downloads whole directories recursively.
- **Resumable Downloads**: Interrupted downloads continue where they stopped; failed connections are retried automatically.
- **Interactive Mode**: Enter REPL mode by running without arguments to execute commands continuously.
- **Progress Bar**: Visual progress bar for transfers.

## 📦 Installation

### Download a prebuilt binary

Prebuilt binaries are published on the
[Releases page](https://github.com/LLIax/tbc/releases) for each tagged version.
Pick the archive for your system:

| System                | Archive                     |
|-----------------------|-----------------------------|
| Linux (x86-64)        | `tbc_Linux_x86_64.tar.gz`   |
| Linux (ARM64)         | `tbc_Linux_arm64.tar.gz`    |
| macOS (Apple Silicon) | `tbc_Darwin_arm64.tar.gz`   |
| macOS (Intel)         | `tbc_Darwin_x86_64.tar.gz`  |
| Windows (x86-64)      | `tbc_Windows_x86_64.zip`    |

#### Linux

```bash
tar -xzf tbc_Linux_x86_64.tar.gz tbc
mkdir -p ~/.local/bin
mv tbc ~/.local/bin/          # or: sudo mv tbc /usr/local/bin/
tbc --help
```

If `tbc` is not found, add `~/.local/bin` to your `PATH` (e.g. in `~/.bashrc` or `~/.zshrc`):

```bash
export PATH="$HOME/.local/bin:$PATH"
```

#### macOS

```bash
tar -xzf tbc_Darwin_arm64.tar.gz tbc
xattr -d com.apple.quarantine tbc   # allow the unsigned binary to run
sudo mv tbc /usr/local/bin/
tbc --help
```

Without the `xattr` step macOS refuses to start the downloaded binary
("cannot be opened because the developer cannot be verified").

#### Windows

1. Extract `tbc.exe` from `tbc_Windows_x86_64.zip`, e.g. to `C:\Tools\tbc`.
2. Add that folder to your `PATH` (Settings → System → About → Advanced system settings →
   Environment Variables), or run it from that folder as `.\tbc.exe`.
3. Open a new terminal and run `tbc --help`.

### Build from source

Requires [Go](https://go.dev/dl/) 1.24 or newer and Git.

```bash
git clone https://github.com/LLIax/tbc.git
cd tbc
go build -o tbc ./cmd/tbc         # Linux / macOS
go build -o tbc.exe ./cmd/tbc     # Windows
```

Or install it straight into `$(go env GOPATH)/bin` (make sure that directory is in your `PATH`):

```bash
go install ./cmd/tbc
```

## 🚀 Usage

### 🔑 Authentication

tbc uses your browser session cookie. To get it:

1. Log in at [terabox.com](https://www.terabox.com) in your browser.
2. Open the developer tools (F12) → **Application** (Chrome/Edge) or **Storage** (Firefox) →
   **Cookies** → `https://www.terabox.com`.
3. Copy the value of the `ndus` cookie.

Then give it to tbc in one of these ways (the value has the form `ndus=YOUR_COOKIE_VALUE`;
you may also paste the browser's complete cookie string, `name=value; name2=value2; ...`):

**Cookie file** (works everywhere):

```bash
echo 'ndus=YOUR_COOKIE_VALUE' > cookie.txt
tbc -c cookie.txt ls
```

**Environment variable**:

```bash
# Linux / macOS (bash, zsh)
export TERABOX_COOKIE='ndus=YOUR_COOKIE_VALUE'
```

```powershell
# Windows (PowerShell)
$env:TERABOX_COOKIE = "ndus=YOUR_COOKIE_VALUE"
```

```bat
:: Windows (cmd.exe)
set TERABOX_COOKIE=ndus=YOUR_COOKIE_VALUE
```

**`.env` file**: tbc also reads `TERABOX_COOKIE` from a `.env` file in the current directory:

```
TERABOX_COOKIE=ndus=YOUR_COOKIE_VALUE
```

The cookie gives full access to your TeraBox account: keep the file private and
don't commit it to Git.

### 💻 Commands

```text
NAME:
   tbc - TeraBox CLI client
            Run without arguments to enter interactive mode.

USAGE:
   tbc [global options] [command [command options]]

COMMANDS:
   ls       List files in a remote directory
   mv       Move remote files or directories
   cp       Copy remote files or directories
   rm       Remove remote files or directories
   mkdir    Make remote directory
   find     Search for files in a remote directory
   info     Show user information
   put      Upload files to TeraBox
   get      Download files or directories (recursively) from TeraBox
   df       Display disk usage of TeraBox storage
   help, h  Shows a list of commands or help for one command

GLOBAL OPTIONS:
   --cookie-file string, -c string  TeraBox cookie file
       # if not specified, use TERABOX_COOKIE environment variable
   --help, -h  show help
```

Run `tbc COMMAND --help` for the options of a command.

### 💡 Examples

#### List files (`ls`)
Supports `ls`-style flags such as `-l` (long format), `-H` (human-readable sizes),
`-r` (reverse), `-t` (sort by time) and `-S` (sort by size).

```bash
tbc ls                  # List current directory
tbc ls /path/to/dir     # List specific directory
tbc ls -l               # Long listing (size, date, etc.)
tbc ls -lH              # Long listing with human-readable sizes
```

#### Download (`get`)
```bash
tbc get remote_file.mp4
tbc get -d ./downloads remote_file.mp4
tbc get -d ./downloads /photos '/videos/*.mp4'   # directories are downloaded recursively
```

Quote wildcards (`'*.mp4'`) on Linux and macOS so that your shell passes them to
tbc instead of expanding them against local files.

Each file is downloaded over several connections (`-n`, default 5) in chunks
(`-s`, default 50M). A chunk whose connection fails is retried from where it
stopped (`--retries`, default 10 failures in a row), and a connection that
stops delivering data is reopened after `--stall-timeout` (default 60s).

While downloading, data goes to `NAME.tbc-part` and progress to
`NAME.tbc-state`. If the download is interrupted (network loss, Ctrl+C, a
crash), run the same command again: it continues from the saved progress,
skips files that are already complete, and renames each file to `NAME` only
when it is finished. Use `--no-resume` to ignore partial and existing files and
download everything again.

#### Upload (`put`)
```bash
tbc put local_file.txt                    # upload to the remote root directory
tbc put -d /remote/dir file1.txt file2.txt
```

#### Interactive mode
Run without arguments to enter interactive mode.

```text
$ tbc
tbc> ls -l
... (file list) ...
tbc> get video.mp4
... (download starts) ...
tbc> exit
```

In interactive mode, arguments are split on spaces and quotes are not
supported, so paths containing spaces only work from the normal command line.

## 📄 License

MIT License. Originally created by [SHA-5010](https://github.com/sha5010).
