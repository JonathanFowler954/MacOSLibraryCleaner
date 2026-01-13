# macOS Library Cleaner

This is a simple tool to clean up common cache and log folders on macOS. It provides an interactive TUI to select which folders to clean.

## Usage

To run the application in interactive TUI mode, use the following command:

```bash
go run . -tui
```

You can also run the application in non-interactive mode. In this mode, the application will ask for confirmation for each folder to be cleaned.

```bash
go run .
```

### Flags

- `-apply`: Perform deletions (default: dry-run)
- `-no-backup`: Skip creating a .tgz backup before deletion
- `-target`: Target Library directory (default: `~/Library`)
- `-top`: Show top N items in Caches/Logs (default: 20)
- `-tui`: Enable interactive TUI mode
- `-config`: Path to the configuration file (default: `config.json`)

## Configuration

The application can be configured by creating a `config.json` file in the same directory as the application. If the file does not exist, a default one will be created.

The `config.json` file contains a list of objects, where each object represents a cleanup target. Each object has the following properties:

- `path`: The path to the directory to be cleaned. It supports `~` as a shortcut for the user's home directory.
- `description`: A description of the cleanup target.
- `contents_only`: A boolean indicating whether to delete only the contents of the directory or the directory itself.
- `default_clean`: A boolean indicating whether the item should be selected for cleaning by default.

### Example `config.json`

```json
[
    {
        "path": "~/Library/Caches",
        "description": "System Caches",
        "contents_only": true,
        "default_clean": true
    },
    {
        "path": "~/Library/Logs",
        "description": "System Logs",
        "contents_only": true,
        "default_clean": true
    },
    {
        "path": "~/Library/Developer/Xcode/DerivedData",
        "description": "Xcode DerivedData",
        "contents_only": false,
        "default_clean": false
    }
]
```
