using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.Drawing;
using System.Globalization;
using System.IO;
using System.Reflection;
using System.Threading;
using System.Threading.Tasks;
using System.Web.Script.Serialization;
using System.Windows.Forms;
using Microsoft.Win32;

internal sealed class OrchardTray : ApplicationContext
{
    private readonly NotifyIcon icon;
    private readonly ContextMenuStrip menu;
    private readonly ToolStripMenuItem status;
    private readonly ToolStripMenuItem pause;
    private readonly ToolStripMenuItem resume;
    private readonly System.Windows.Forms.Timer timer;
    private bool updating;
    private static readonly string Root = Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.CommonApplicationData), "RunnerOrchard");

    [STAThread]
    private static int Main(string[] args)
    {
        if (args.Length == 2 && args[0] == "--check-version")
        {
            var version = (AssemblyInformationalVersionAttribute)Attribute.GetCustomAttribute(
                Assembly.GetExecutingAssembly(), typeof(AssemblyInformationalVersionAttribute));
            return version != null && version.InformationalVersion == args[1] ? 0 : 1;
        }
        if (args.Length == 1 && args[0] == "--check")
        {
            try { ReadStatus("status"); return 0; }
            catch { return 1; }
        }
        string next = CurrentReplacement();
        if (next != null && Launch(next)) return 0;
        bool handoff = args.Length == 1 && args[0] == "--handoff";
        using (var mutex = new Mutex(false, @"Local\RunnerOrchardGuiTray"))
        {
            bool acquired;
            try { acquired = mutex.WaitOne(handoff ? 30000 : 0); }
            catch (AbandonedMutexException) { acquired = true; }
            if (!acquired) return 0;
            try
            {
                Application.EnableVisualStyles();
                Application.SetCompatibleTextRenderingDefault(false);
                using (var tray = new OrchardTray()) Application.Run(tray);
            }
            finally { mutex.ReleaseMutex(); }
        }
        return 0;
    }

    private static bool Launch(string executable)
    {
        try
        {
            // The replacement waits for the running tray to release its
            // mutex; keep the current tray if starting it fails.
            using (var child = Process.Start(new ProcessStartInfo(executable, "--handoff") { UseShellExecute = false }))
                return child != null;
        }
        catch { return false; }
    }

    private static string CurrentReplacement()
    {
        try
        {
            using (var key = Registry.LocalMachine.OpenSubKey(@"SOFTWARE\Microsoft\Windows\CurrentVersion\Run"))
            {
                var command = key == null ? null : key.GetValue("RunnerOrchard") as string;
                if (String.IsNullOrEmpty(command)) return null;
                var target = Path.GetFullPath(command.Trim('"'));
                var versions = Path.Combine(Root, "versions") + Path.DirectorySeparatorChar;
                if (!(target.StartsWith(versions, StringComparison.OrdinalIgnoreCase) ||
                      String.Equals(target, Path.Combine(Root, "orchard-tray.exe"), StringComparison.OrdinalIgnoreCase)) ||
                    !String.Equals(Path.GetFileName(target), "orchard-tray.exe", StringComparison.OrdinalIgnoreCase) ||
                    String.Equals(target, Application.ExecutablePath, StringComparison.OrdinalIgnoreCase) || !File.Exists(target)) return null;
                return target;
            }
        }
        catch { return null; }
    }

    private OrchardTray()
    {
        menu = new ContextMenuStrip();
        status = new ToolStripMenuItem("Checking Orchard status") { Enabled = false };
        pause = new ToolStripMenuItem("Pause…") { Enabled = false };
        resume = new ToolStripMenuItem("Resume") { Enabled = false };
        menu.Items.AddRange(new ToolStripItem[] { status, pause, resume, new ToolStripSeparator(),
            new ToolStripMenuItem("Exit tray app", null, delegate { ExitThread(); }) });
        pause.Click += async delegate
        {
            timer.Stop();
            decimal? hours = AskDuration();
            if (hours.HasValue)
                await UpdateStatus("pause -hours " + hours.Value.ToString(CultureInfo.InvariantCulture), true);
            else
                timer.Start();
        };
        resume.Click += async delegate { await UpdateStatus("resume", true); };
        icon = new NotifyIcon { Icon = SystemIcons.Application, ContextMenuStrip = menu,
            Text = "Runner Orchard", Visible = true };
        timer = new System.Windows.Forms.Timer { Interval = 1000 };
        timer.Tick += async delegate
        {
            if (!updating)
            {
                var replacement = CurrentReplacement();
                if (replacement != null && Launch(replacement))
                {
                    ExitThread();
                    return;
                }
            }
            await UpdateStatus("status", false);
        };
        timer.Start();
    }

    private async Task UpdateStatus(string command, bool showError)
    {
        if (updating) return;
        timer.Stop();
        updating = true;
        pause.Enabled = resume.Enabled = false;
        try
        {
            var state = await Task.Run(delegate { return ReadStatus(command); });
            var label = Convert.ToString(state["state"]).Replace('-', ' ');
            if (Convert.ToBoolean(state["busy"])) label += ", job running";
            object value;
            if (state.TryGetValue("power_warning", out value)) label += ", check AC settings";
            DateTimeOffset until = default(DateTimeOffset);
            bool paused = state.TryGetValue("pause_until", out value)
                && DateTimeOffset.TryParse(Convert.ToString(value), CultureInfo.InvariantCulture, DateTimeStyles.None, out until)
                && until > DateTimeOffset.Now;
            if (paused)
            {
                label += String.Format(", {0} min left", Math.Ceiling((until - DateTimeOffset.Now).TotalMinutes));
            }
            status.Text = label;
            icon.Text = ("Orchard: " + label).Substring(0, Math.Min(63, label.Length + 9));
            pause.Enabled = true;
            resume.Enabled = paused;
        }
        catch
        {
            status.Text = "Service unavailable";
            icon.Text = "Orchard: service unavailable";
            if (showError) MessageBox.Show("Orchard did not accept this request.", "Runner Orchard");
        }
        finally
        {
            updating = false;
            if (icon.Visible)
            {
                timer.Interval = 5000;
                timer.Start();
            }
        }
    }

    private static Dictionary<string, object> ReadStatus(string command)
    {
        var start = new ProcessStartInfo(Path.Combine(Root, "orchard.exe"), command)
        {
            UseShellExecute = false,
            CreateNoWindow = true,
            RedirectStandardOutput = true,
            RedirectStandardError = true
        };
        using (var child = Process.Start(start))
        {
            var response = child.StandardOutput.ReadToEndAsync();
            var errors = child.StandardError.ReadToEndAsync();
            if (!child.WaitForExit(4000))
            {
                child.Kill();
                throw new TimeoutException();
            }
            if (child.ExitCode != 0) throw new InvalidOperationException(errors.GetAwaiter().GetResult());
            return new JavaScriptSerializer().Deserialize<Dictionary<string, object>>(response.GetAwaiter().GetResult());
        }
    }

    private static decimal? AskDuration()
    {
        using (var form = new Form { Text = "Pause Runner Orchard", ClientSize = new Size(260, 100),
            FormBorderStyle = FormBorderStyle.FixedDialog, StartPosition = FormStartPosition.CenterScreen,
            MinimizeBox = false, MaximizeBox = false })
        {
            var label = new Label { Text = "Hours", Location = new Point(14, 18), AutoSize = true };
            var hours = new NumericUpDown { Location = new Point(78, 15), DecimalPlaces = 2,
                Minimum = 0.01M, Maximum = 8760, Value = 4 };
            var ok = new Button { Text = "Pause", Location = new Point(78, 54), DialogResult = DialogResult.OK };
            var cancel = new Button { Text = "Cancel", Location = new Point(163, 54), DialogResult = DialogResult.Cancel };
            form.Controls.AddRange(new Control[] { label, hours, ok, cancel });
            form.AcceptButton = ok;
            form.CancelButton = cancel;
            return form.ShowDialog() == DialogResult.OK ? hours.Value : (decimal?)null;
        }
    }

    protected override void ExitThreadCore()
    {
        timer.Stop();
        icon.Visible = false;
        base.ExitThreadCore();
    }

    protected override void Dispose(bool disposing)
    {
        if (disposing)
        {
            timer.Dispose();
            icon.Dispose();
            menu.Dispose();
        }
        base.Dispose(disposing);
    }
}
