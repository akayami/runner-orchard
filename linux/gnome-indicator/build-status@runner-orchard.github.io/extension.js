import Clutter from 'gi://Clutter';
import Gio from 'gi://Gio';
import GLib from 'gi://GLib';
import St from 'gi://St';

import {Extension} from 'resource:///org/gnome/shell/extensions/extension.js';
import * as Main from 'resource:///org/gnome/shell/ui/main.js';
import * as PanelMenu from 'resource:///org/gnome/shell/ui/panelMenu.js';

import {describe} from './state.js';

const STATUS_FILE = '/run/runner-orchard-agent/status.json';
const INTERVAL_SECONDS = 3;

export default class BuildStatusExtension extends Extension {
    enable() {
        // No menu and no reaction to clicks: it only displays.
        this._item = new PanelMenu.Button(0, this.metadata.name, true);
        this._item.reactive = false;
        this._item.can_focus = false;
        this._icon = new St.Icon({style_class: 'system-status-icon'});
        this._label = new St.Label({y_align: Clutter.ActorAlign.CENTER});
        const box = new St.BoxLayout({style_class: 'panel-status-indicators-box'});
        box.add_child(this._icon);
        box.add_child(this._label);
        this._item.add_child(box);
        this._show(null);
        Main.panel.addToStatusArea(this.uuid, this._item, 0, 'right');

        this._file = Gio.File.new_for_path(STATUS_FILE);
        this._cancellable = new Gio.Cancellable();
        this._read();
        this._timer = GLib.timeout_add_seconds(GLib.PRIORITY_LOW, INTERVAL_SECONDS, () => {
            this._read();
            return GLib.SOURCE_CONTINUE;
        });
    }

    // Also runs when the session changes to a mode that metadata.json does not list.
    disable() {
        GLib.source_remove(this._timer);
        this._cancellable.cancel();
        this._item.destroy();
        this._timer = this._cancellable = this._file = this._item = this._icon = this._label = null;
    }

    _read() {
        const cancellable = this._cancellable;
        this._file.load_contents_async(cancellable, (file, result) => {
            let text = null;
            try {
                text = new TextDecoder().decode(file.load_contents_finish(result)[1]);
            } catch {
                // Missing or unreadable: unknown.
            }
            if (!cancellable.is_cancelled())
                this._show(text);
        });
    }

    _show(content) {
        const {text, icon} = describe(content, GLib.get_real_time() / 1e6);
        this._label.text = text;
        this._icon.icon_name = icon;
        this._item.accessible_name = text;
    }
}
