import { Button, SettingsSection } from "@braedonsaunders/appkit-ui";
import {
  Baby,
  Heart,
  KeyRound,
  Languages,
  Link2,
  ListChecks,
  LogOut,
  MonitorSmartphone,
  ShieldCheck,
  Snowflake,
  UserRound,
} from "lucide-react";
import { useState } from "react";
import { ConsoleAvatar } from "../../components/ConsoleImage";
import { ViewerContactForm } from "../../components/ViewerContactForm";
import { t } from "../../i18n";
import { parseViewerContact } from "../../lib/contact";
import { useAsync } from "../../lib/hooks";
import { PortalMetadataLanguage } from "../viewers/MetadataLanguage";
import { ProfileEditor } from "../viewers/ProfileEditor";
import { PortalHeartWatchlist } from "./HeartWatchlist";
import { MyKids, ParentsGuideLimits, useMyKids, useParentsGuide } from "./MyKids";
import { MyRequests, useMyRequests } from "./MyRequests";
import { PortalTrakt } from "./PortalTrakt";
import { SeasonalThemes, useSeasonalThemes } from "./SeasonalThemes";
import { PortalSections, type PortalSection } from "./Sections";
import {
  ConnectedSignIns,
  PasswordForm,
  SignedInDevices,
  passwordTitle,
  useSignIn,
} from "./SignInMethods";
import { request } from "./portal-request";

export type Viewer = {
  id: number;
  isOwner?: boolean;
  username?: string;
  title?: string;
  needsSignInSetup: boolean;
  hasSeasons?: boolean;
};

export const viewerDisplayName = (viewer: Viewer) =>
  viewer.title || viewer.username || t("Account");

/** Who the viewer is and how they sign in: one short screen for each. */
export function Account({
  token,
  viewer,
  open,
  onRenamed,
  onSignOut,
}: {
  token: string;
  viewer: Viewer;
  /** The open screen, from the address. */
  open?: string;
  onRenamed: (name: string) => void;
  onSignOut: () => void;
}) {
  const signIn = useSignIn("/me", token);
  const requests = useMyRequests(token);
  const linkedKids = useMyKids(token);
  const guide = useParentsGuide(token);
  const themes = useSeasonalThemes(token, viewer.hasSeasons === true);
  const sections: (PortalSection | null)[] = [
    {
      key: "profile",
      label: t("Profile"),
      icon: <UserRound />,
      value: viewerDisplayName(viewer),
      content: <Profile token={token} viewer={viewer} onRenamed={onRenamed} />,
    },
    {
      key: "password",
      label: passwordTitle(signIn),
      icon: <KeyRound />,
      content: <PasswordForm signIn={signIn} />,
    },
    {
      key: "devices",
      label: t("Devices"),
      icon: <MonitorSmartphone />,
      value: signIn.devices.length
        ? t("{count} signed in", { count: signIn.devices.length })
        : undefined,
      content: <SignedInDevices signIn={signIn} />,
    },
    {
      key: "connected",
      label: t("Connected accounts"),
      icon: <Link2 />,
      content: (
        <SettingsSection title={t("Connected accounts")}>
          <ConnectedSignIns signIn={signIn} />
          <PortalTrakt token={token} />
        </SettingsSection>
      ),
    },
    {
      key: "language",
      label: t("Language"),
      icon: <Languages />,
      content: <PortalMetadataLanguage token={token} />,
    },
    {
      key: "heart",
      label: t("Heart in Jellyfin and Emby"),
      icon: <Heart />,
      content: <PortalHeartWatchlist token={token} />,
    },
    requests.length > 0
      ? {
          key: "requests",
          label: t("What you asked for"),
          icon: <ListChecks />,
          content: <MyRequests requests={requests} />,
        }
      : null,
    linkedKids.kids.length > 0
      ? {
          key: "kids",
          label: t("My kids"),
          icon: <Baby />,
          value: linkedKids.kids.map((kid) => kid.name).join(", "),
          content: <MyKids token={token} linked={linkedKids} />,
        }
      : null,
    guide
      ? {
          key: "limits",
          label: t("My Parents Guide limits"),
          icon: <ShieldCheck />,
          value: guide.guide.contentGuideEnabled ? t("On") : t("Off"),
          content: <ParentsGuideLimits limits={guide} />,
        }
      : null,
    themes
      ? {
          key: "themes",
          label: t("Seasonal themes"),
          icon: <Snowflake />,
          value: themes.prefs.allOff ? t("Off") : t("On"),
          content: <SeasonalThemes themes={themes} />,
        }
      : null,
  ];
  return (
    <PortalSections
      title={t("Account")}
      path="/me/account"
      open={open}
      sections={sections.filter((section) => section !== null)}
      foot={
        <Button
          type="button"
          variant="ghost"
          className="w-full gap-2.5 max-md:border max-md:border-border max-md:bg-surface md:justify-start md:px-2.5"
          onClick={onSignOut}
        >
          <LogOut size={15} aria-hidden /> {t("Sign out")}
        </Button>
      }
    />
  );
}

function Profile({
  token,
  viewer,
  onRenamed,
}: {
  token: string;
  viewer: Viewer;
  onRenamed: (name: string) => void;
}) {
  const [editing, setEditing] = useState(false);
  const name = viewerDisplayName(viewer);
  return (
    <>
      <SettingsSection>
        <div className="flex flex-wrap items-center gap-4 px-5 py-4">
          <ConsoleAvatar name={name} size={48} />
          <div className="min-w-0 flex-[1_1_8rem] [overflow-wrap:anywhere]">
            <h2 className="text-sm font-semibold text-fg">{name}</h2>
            {viewer.username && viewer.username !== name ? (
              <p className="text-sm text-fg-muted">{viewer.username}</p>
            ) : null}
          </div>
          <Button
            variant="outline"
            type="button"
            aria-label={t("Edit profile")}
            onClick={() => setEditing(true)}
          >
            {t("Edit")}
          </Button>
        </div>
      </SettingsSection>
      {viewer.isOwner ? null : <YourContactInfo key={token} token={token} />}
      {editing ? (
        <ProfileEditor
          name={viewer.title || viewer.username || ""}
          path="/me/profile"
          token={token}
          onClose={() => setEditing(false)}
          onSaved={onRenamed}
        />
      ) : null}
    </>
  );
}

function YourContactInfo({ token }: { token: string }) {
  const contact = useAsync(
    async (signal) =>
      parseViewerContact(await request("/contact-info", token, undefined, undefined, signal)),
    [token],
  );
  return (
    <SettingsSection title={t("Your contact info")}>
      <div className="px-5 py-4">
        {contact.loading ? (
          <p role="status" className="text-sm text-fg-muted">
            {t("Loading…")}
          </p>
        ) : contact.error || !contact.data ? (
          <div className="space-y-2">
            <p role="alert" className="text-sm text-danger">
              {t("The request could not be completed. Try again.")}
            </p>
            <Button variant="secondary" onClick={() => void contact.reload()}>
              {t("Try again")}
            </Button>
          </div>
        ) : (
          <ViewerContactForm
            initial={contact.data}
            save={async (value) =>
              parseViewerContact(await request("/contact-info", token, value, "PUT"))
            }
          />
        )}
      </div>
    </SettingsSection>
  );
}
