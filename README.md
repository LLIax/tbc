# TeraBox CLI (tbc)

![tbc_logo](https://repository-images.githubusercontent.com/963345828/78ea40a2-977c-4de4-b24d-74d9f3cef4c6)

A simple and powerful command-line client for TeraBox, written in Go.
It supports `ls`-like file listing, memory-efficient split upload/download, and an interactive mode (REPL).

## ✨ Features

- **Unix-like Experience**: Familiar commands like `ls`, `cp`, `mv`, `rm`.
- **Rich Display**: `ls` command supports ANSI colors and grid display, automatically adjusting to terminal width.
- **Memory Efficient**: Implements streaming processing to minimize memory usage even during large file uploads/downloads.
- **Interactive Mode**: Enter REPL mode by running without arguments to execute commands continuously.
- **Progress Bar**: Visual progress bar for transfers.
- **Resumable Downloads**: Interrupted downloads continue where they stopped; failed connections are retried automatically.

## 📦 Installation

### Download Binary
Download the latest binary from the Releases page (Coming soon).

### Build from Source

Requires Go 1.24 or higher.

```bash
git clone https://github.com/yourusername/tbc.git
cd tbc
go build -o tbc.exe ./cmd/tbc
```

## 🚀 Usage

### 🔑 Authentication

You need a TeraBox cookie (`ndus`). Get it via browser developer tools and set it in the `TERABOX_COOKIE` environment variable, or save it to a file and use the `-c` option.

```bash
# Set via environment variable (PowerShell)
$env:TERABOX_COOKIE = "ndus=YOUR_COOKIE_VALUE; ..."

# Or load from file
./tbc.exe -c cookie.txt ls
```

### 💻 Commands

```text
NAME:
   tbc - TeraBox CLI client
            Run without arguments to enter interactive mode.

USAGE:
   tbc [global options] [command [command options]]

AUTHOR:
   SHA-5010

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

### 💡 Examples

#### List Files (`ls`)
Supports standard `ls` flags like `-l` (long format), `-h` (human-readable), `-r` (reverse), `-t` (sort by time), and `-S` (sort by size).

```bash
tbc ls                  # List current directory
tbc ls /path/to/dir     # List specific directory
tbc ls -l               # Long listing (size, date, etc.)
tbc ls -lh              # Human-readable sizes
```

#### Download (`get`)
```bash
tbc get remote_file.mp4
tbc get -d ./downloads remote_file.mp4
tbc get -d ./downloads /photos /videos/*.mp4   # directories are downloaded recursively
```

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
tbc put local_file.txt /remote/dir
```

#### Interactive Mode
Run without arguments to enter interactive mode.

```bash
$ ./tbc.exe
tbc> ls -l
... (file list) ...
tbc> get video.mp4
... (download starts) ...
tbc> exit
```

## 📄 License

MIT License
