namespace CmdMgr.ViewModels;

/// <summary>
/// The production enum lives beside WPF process code. Tests compile the models
/// without the Windows desktop SDK, so they supply the same four values.
/// </summary>
public enum ProcessStatus
{
    Running,
    Success,
    Failed,
    Stopped
}
