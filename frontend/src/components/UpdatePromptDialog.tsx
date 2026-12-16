import { useEffect, useRef, useState } from "react";
import { Lang, t } from "../lib/i18n";
import { errString } from "../lib/errors";
import { ApplyUpdate, UpdateInstallSupported } from "../../wailsjs/go/main/App";
import { updater } from "../../wailsjs/go/models";
import { Modal } from "./Modal";

// If the app is still alive this long after the install started, quitting was
// blocked (the installer waits 30 s, then gives up without changing anything)
// — the backend allows another try after the same 45 s.
const INSTALL_STUCK_MS = 45_000;

interface Props {
    lang: Lang;
    info: updater.UpdateInfo;
    onClose: () => void;
}

export function UpdatePromptDialog({ lang, info, onClose }: Props) {
    const [busy, setBusy] = useState(false);
    const [err, setErr] = useState<string | null>(null);
    const [stuck, setStuck] = useState(false);
    // Windows installs in-app; Linux/macOS only open the release page and keep
    // running. null = not known yet (treated as "installs" for the label).
    const [canInstall, setCanInstall] = useState<boolean | null>(null);
    const stuckTimer = useRef<number | undefined>(undefined);

    useEffect(() => {
        UpdateInstallSupported().then(setCanInstall).catch(() => setCanInstall(false));
        return () => window.clearTimeout(stuckTimer.current);
    }, []);

    const handleYes = async () => {
        setErr(null);
        setStuck(false);
        if (canInstall === false) {
            // Linux/macOS: the release page opens in the browser and the app
            // keeps running — nothing left to wait for, so close.
            try {
                await ApplyUpdate(info);
                onClose();
            } catch (e) {
                setErr(errString(e));
            }
            return;
        }
        setBusy(true);
        // ApplyUpdate triggers wailsruntime.Quit asynchronously; the window
        // will close on its own. Leave the dialog showing the "applying" copy
        // until then — unless quitting was blocked: then reset and say so.
        window.clearTimeout(stuckTimer.current);
        stuckTimer.current = window.setTimeout(() => {
            setBusy(false);
            setStuck(true);
        }, INSTALL_STUCK_MS);
        try {
            await ApplyUpdate(info);
        } catch (e) {
            window.clearTimeout(stuckTimer.current);
            setErr(errString(e));
            setBusy(false);
        }
    };

    return (
        <Modal
            title={busy ? t(lang, "update.applying.title") : t(lang, "update.prompt.title")}
            width={460}
            onClose={busy ? undefined : onClose}
            footer={
                <>
                    <button onClick={onClose} disabled={busy}>
                        {t(lang, "update.prompt.no")}
                    </button>
                    <button className="primary" onClick={handleYes} disabled={busy}>
                        {busy
                            ? t(lang, "common.loading")
                            : t(lang, canInstall === false ? "update.prompt.download" : "update.prompt.yes")}
                    </button>
                </>
            }
        >
            {busy ? (
                <div style={{ fontSize: 13 }}>{t(lang, "update.applying.body")}</div>
            ) : (
                <div style={{ fontSize: 13 }}>
                    {t(lang, "update.prompt.body", {
                        latest: info.latestVersion,
                        current: info.currentVersion,
                    })}
                </div>
            )}
            {stuck && (
                <div style={{ color: "var(--warning, #d29922)", fontSize: 12, marginTop: 10 }}>
                    {t(lang, "update.stuck")}
                </div>
            )}
            {err && (
                <div style={{ color: "var(--danger)", fontSize: 12, marginTop: 10 }}>
                    {t(lang, "update.failed", { err })}
                </div>
            )}
        </Modal>
    );
}
