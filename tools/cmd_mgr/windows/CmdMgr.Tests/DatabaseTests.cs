using CmdMgr.Models;
using Microsoft.Data.Sqlite;
using Xunit;

namespace CmdMgr.Tests;

/// <summary>
/// Database() always opens ApplicationData/CmdMgr. Each test points
/// XDG_CONFIG_HOME at its own temp directory and aborts if that redirect did
/// not take, so a run cannot create cmd_mgr.db in the real user profile.
/// </summary>
public sealed class DatabaseTests : IDisposable
{
    private readonly string _root;

    public DatabaseTests()
    {
        _root = Path.Combine(Path.GetTempPath(), "cmdmgr-" + Guid.NewGuid().ToString("N"));
        Directory.CreateDirectory(_root);
        Environment.SetEnvironmentVariable("XDG_CONFIG_HOME", _root);
        var actual = Environment.GetFolderPath(Environment.SpecialFolder.ApplicationData);
        if (!string.Equals(actual, _root, StringComparison.Ordinal))
        {
            throw new InvalidOperationException(
                $"Refusing to open a database: ApplicationData is '{actual}', not '{_root}'.");
        }
    }

    public void Dispose()
    {
        try
        {
            Directory.Delete(_root, recursive: true);
        }
        catch (IOException)
        {
            // A failed test may still be holding the file. Leave the temp root;
            // it is outside the repository and the user profile.
        }
    }

    private string DbPath => Path.Combine(_root, "CmdMgr", "cmd_mgr.db");

    [Fact]
    public void Fresh_database_is_empty_wal_and_lives_under_the_temp_root()
    {
        using (var db = new Database())
        {
            Assert.Empty(db.GetAllCommands());
        }

        Assert.StartsWith(_root + Path.DirectorySeparatorChar, DbPath, StringComparison.Ordinal);
        Assert.True(File.Exists(DbPath));

        using var conn = OpenRaw();
        using var cmd = conn.CreateCommand();
        cmd.CommandText = "PRAGMA journal_mode";
        Assert.Equal("wal", cmd.ExecuteScalar()?.ToString());
    }

    [Fact]
    public void Commands_round_trip_quotes_blank_directories_and_reopen()
    {
        int id;
        using (var db = new Database())
        {
            id = db.AddCommand("O'Hara", "echo \"hi\"", "one-shot", " \t");
            var kept = db.AddCommand("work", "pwd", "long-running", " /work ");
            db.UpdateCommand(kept, "work", "pwd -P", "long-running", "\u3000");
            db.UpdateCommand(999, "missing", "nope", "one-shot", "/tmp");

            var commands = db.GetAllCommands();
            var named = commands.ToDictionary(command => command.Name);
            Assert.Equal("echo \"hi\"", named["O'Hara"].CommandText);
            Assert.Null(named["O'Hara"].WorkingDirectory);
            Assert.Equal("pwd -P", named["work"].CommandText);
            Assert.Null(named["work"].WorkingDirectory);
            Assert.DoesNotContain(commands, command => command.Name == "missing");
        }

        using var reopened = new Database();
        var again = reopened.GetAllCommands().Single(command => command.Id == id);
        Assert.Equal("O'Hara", again.Name);
        Assert.Null(again.WorkingDirectory);
    }

    [Fact]
    public void History_orders_by_start_preserves_text_and_cascades_on_delete()
    {
        using var db = new Database();
        var commandId = db.AddCommand("job", "echo ok", "one-shot", null);
        var later = new DateTime(2024, 5, 6, 7, 8, 9, DateTimeKind.Unspecified).AddMilliseconds(123);
        var earlier = new DateTime(2024, 1, 1, 0, 0, 0, DateTimeKind.Unspecified);
        var laterId = db.AddHistoryEntry(commandId, later, "running");
        var earlierId = db.AddHistoryEntry(commandId, earlier, "running");
        var end = later.AddSeconds(90);
        db.UpdateHistoryEntry(laterId, end, "success", "line\nO'Hara\t尾");
        db.UpdateHistoryEntry(123456, end, "failed", "ignored");

        var history = db.GetHistory(commandId);
        Assert.Equal([laterId, earlierId], history.Select(entry => entry.Id).ToArray());
        Assert.Equal(later, history[0].StartTime);
        Assert.Equal(end, history[0].EndTime);
        Assert.Equal("success", history[0].Status);
        Assert.Equal("line\nO'Hara\t尾", history[0].Output);
        Assert.Equal("1m 30s", history[0].Duration);
        Assert.Null(history[1].EndTime);
        Assert.Null(history[1].Output);
        Assert.Null(history[1].Duration);
        Assert.Empty(db.GetHistory(999));

        db.DeleteCommand(commandId);
        Assert.Empty(db.GetAllCommands());
        Assert.Empty(db.GetHistory(commandId));
    }

    [Fact]
    public void History_for_an_unknown_command_is_rejected_by_the_foreign_key()
    {
        using var db = new Database();
        var ex = Assert.ThrowsAny<Exception>(() =>
            db.AddHistoryEntry(404, new DateTime(2024, 1, 1), "running"));
        Assert.Contains("FOREIGN KEY", ex.Message, StringComparison.OrdinalIgnoreCase);
    }

    [Fact]
    public void Legacy_schema_gains_working_directory_without_losing_rows()
    {
        Directory.CreateDirectory(Path.GetDirectoryName(DbPath)!);
        using (var conn = OpenRaw())
        {
            using var create = conn.CreateCommand();
            create.CommandText = """
                CREATE TABLE commands (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    name TEXT NOT NULL,
                    command TEXT NOT NULL,
                    cmd_type TEXT NOT NULL,
                    created_at DATETIME DEFAULT CURRENT_TIMESTAMP
                )
                """;
            create.ExecuteNonQuery();
            using var insert = conn.CreateCommand();
            insert.CommandText = """
                INSERT INTO commands (name, command, cmd_type, created_at)
                VALUES ('legacy', 'echo hi', 'one-shot', '2020-01-02 03:04:05')
                """;
            insert.ExecuteNonQuery();
        }

        using (var db = new Database())
        {
            var command = Assert.Single(db.GetAllCommands());
            Assert.Equal("legacy", command.Name);
            Assert.Equal("echo hi", command.CommandText);
            Assert.Null(command.WorkingDirectory);
            Assert.Equal(new DateTime(2020, 1, 2, 3, 4, 5), command.CreatedAt);
            var id = db.AddCommand("after", "true", "one-shot", "/tmp");
            Assert.True(id > command.Id);
        }

        using var again = new Database();
        Assert.Equal(2, again.GetAllCommands().Count);
        using var check = OpenRaw();
        using var columns = check.CreateCommand();
        columns.CommandText = "SELECT COUNT(*) FROM pragma_table_info('commands') WHERE name = 'working_directory'";
        Assert.Equal(1, Convert.ToInt32(columns.ExecuteScalar()));
    }

    [Fact]
    public void Commands_are_listed_newest_created_at_first()
    {
        int olderId;
        int newerId;
        using (var db = new Database())
        {
            olderId = db.AddCommand("older", "a", "one-shot", null);
            newerId = db.AddCommand("newer", "b", "one-shot", null);
        }

        using (var conn = OpenRaw())
        {
            using (var older = conn.CreateCommand())
            {
                older.CommandText = "UPDATE commands SET created_at = '2020-01-01 00:00:00' WHERE id = $id";
                older.Parameters.AddWithValue("$id", olderId);
                older.ExecuteNonQuery();
            }
            using var newer = conn.CreateCommand();
            newer.CommandText = "UPDATE commands SET created_at = '2024-06-01 00:00:00' WHERE id = $id";
            newer.Parameters.AddWithValue("$id", newerId);
            newer.ExecuteNonQuery();
        }

        using var reopened = new Database();
        var ordered = reopened.GetAllCommands();
        Assert.Equal([newerId, olderId], ordered.Select(command => command.Id).ToArray());
    }

    [Fact]
    public void Unparseable_created_at_falls_back_to_now()
    {
        using (var db = new Database())
        {
            db.AddCommand("broken", "echo", "one-shot", null);
        }

        using (var conn = OpenRaw())
        {
            using var cmd = conn.CreateCommand();
            cmd.CommandText = "UPDATE commands SET created_at = 'not-a-date'";
            cmd.ExecuteNonQuery();
        }

        var before = DateTime.Now;
        using var reopened = new Database();
        var created = Assert.Single(reopened.GetAllCommands()).CreatedAt;
        var after = DateTime.Now;
        Assert.InRange(created, before.AddSeconds(-1), after.AddSeconds(1));
    }

    [Fact]
    public void Corrupt_file_and_directory_path_fail_without_leaving_the_temp_root()
    {
        Directory.CreateDirectory(Path.GetDirectoryName(DbPath)!);
        File.WriteAllText(DbPath, "this is not a database");
        var corrupt = Assert.ThrowsAny<Exception>(() => new Database());
        Assert.Contains("database", corrupt.ToString(), StringComparison.OrdinalIgnoreCase);
        Assert.StartsWith(_root, DbPath, StringComparison.Ordinal);

        File.Delete(DbPath);
        Directory.CreateDirectory(DbPath);
        Assert.ThrowsAny<Exception>(() => new Database());
    }

    [Theory]
    [InlineData(0, "0s")]
    [InlineData(59, "59s")]
    [InlineData(60, "1m 0s")]
    [InlineData(3599, "59m 59s")]
    [InlineData(3600, "1h 0m")]
    [InlineData(3661, "1h 1m")]
    [InlineData(-5, "-5s")]
    public void Duration_formats_elapsed_seconds(int seconds, string expected)
    {
        var start = new DateTime(2024, 1, 1, 0, 0, 0);
        var entry = new CommandHistory { StartTime = start, EndTime = start.AddSeconds(seconds) };
        Assert.Equal(expected, entry.Duration);
    }

    [Fact]
    public void Duration_is_null_until_the_run_ends()
    {
        Assert.Null(new CommandHistory { StartTime = DateTime.UnixEpoch }.Duration);
    }

    private SqliteConnection OpenRaw()
    {
        var conn = new SqliteConnection($"Data Source={DbPath}");
        conn.Open();
        return conn;
    }
}
