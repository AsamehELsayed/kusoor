import { useState } from "react";
import { Backstage } from "./Backstage";
import { Investor } from "./Investor";
import { loadSession, saveSession, type Session } from "./session";

type Screen = "investor" | "backstage";

export function App() {
  const [session, setSession] = useState(loadSession);
  const userKey = session.keys[session.user];
  const [screen, setScreen] = useState<Screen>(userKey ? "investor" : "backstage");

  function change(next: Session) {
    saveSession(next);
    setSession(next);
  }

  const tab = (name: Screen, label: string) => (
    <button type="button" aria-current={screen === name ? "page" : undefined} onClick={() => setScreen(name)}>
      {label}
    </button>
  );

  return (
    <>
      <p className="simulation">محاكاة، مفيش فلوس حقيقية</p>
      <header>
        <h1>كسور</h1>
        {Object.keys(session.keys).length > 0 && (
          <label className="who">
            المستخدم
            <select value={session.user} onChange={(e) => change({ ...session, user: e.target.value })}>
              {Object.keys(session.keys).map((id) => (
                <option key={id}>{id}</option>
              ))}
            </select>
          </label>
        )}
        <nav aria-label="الشاشات">
          {tab("investor", "المستثمر")}
          {tab("backstage", "ورا الكواليس")}
        </nav>
      </header>
      <main>
        {screen === "backstage" ? (
          <Backstage session={session} change={change} openInvestor={() => setScreen("investor")} />
        ) : userKey ? (
          <Investor key={userKey} userKey={userKey} />
        ) : (
          <section>
            <h2>لسه مفيش مستخدم</h2>
            <p>اعمل مستخدم وضيفله إيداع، وبعدين ارجع هنا.</p>
            <button type="button" className="primary" onClick={() => setScreen("backstage")}>ابدأ من ورا الكواليس</button>
          </section>
        )}
      </main>
    </>
  );
}
