using CmdMgr.Models;
using CmdMgr.ViewModels;
using Xunit;

namespace CmdMgr.Tests;

public class CommandModelTests
{
    [Fact]
    public void DisplayCommand_keeps_exactly_80_characters_and_marks_the_81st()
    {
        var exact = new string('a', 80);
        var longer = new string('测', 81);

        Assert.Equal("", new Command().DisplayCommand);
        Assert.Equal(exact, new Command { CommandText = exact }.DisplayCommand);
        Assert.Equal(new string('测', 80) + "…", new Command { CommandText = longer }.DisplayCommand);
    }

    [Fact]
    public void Status_notifies_running_and_has_run_and_ignores_the_same_value()
    {
        var command = new Command();
        var names = new List<string?>();
        command.PropertyChanged += (_, e) => names.Add(e.PropertyName);

        Assert.Null(command.Status);
        Assert.False(command.IsRunning);
        Assert.False(command.HasRun);
        Assert.True(command.IsOneShot);
        Assert.False(command.IsLongRunning);

        command.Status = ProcessStatus.Running;
        command.Status = ProcessStatus.Running;
        Assert.Equal(["Status", "IsRunning", "HasRun"], names);
        Assert.True(command.IsRunning);
        Assert.True(command.HasRun);

        command.Status = ProcessStatus.Success;
        Assert.False(command.IsRunning);
        Assert.True(command.HasRun);
        Assert.Equal(ProcessStatus.Success, command.Status);
    }

    [Theory]
    [InlineData("long-running", true)]
    [InlineData("one-shot", false)]
    [InlineData("Long-running", false)]
    public void Long_running_matches_the_stored_type_exactly(string cmdType, bool expected)
    {
        var command = new Command { CmdType = cmdType };
        Assert.Equal(expected, command.IsLongRunning);
        Assert.Equal(cmdType == "one-shot", command.IsOneShot);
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
}
