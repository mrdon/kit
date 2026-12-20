import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { BrowserRouter, Routes, Route } from 'react-router-dom';
import Shell from './Shell';
import Launcher from './Launcher';
import Integrations from './pages/Integrations';
import AppsSettings from './pages/AppsSettings';
import SquareShifts from './pages/SquareShifts';
import Kiosk from './pages/Kiosk';
import Trivia from './pages/Trivia';
import TriviaSetup from './pages/trivia/setup';
import TriviaLive from './pages/trivia/live';
import TriviaQuestions from './pages/TriviaQuestions';
import Hoppers from './pages/Hoppers';
import HoppersLive from './pages/hoppers/live';
import HoppersSettings from './pages/HoppersSettings';
import Menu from './pages/Menu';
import MenuPrintSettings from './pages/MenuPrintSettings';
import MenuHappyHour from './pages/MenuHappyHour';
import MenuEightySixChannel from './pages/MenuEightySixChannel';
import Widget from './pages/Widget';
import Tasks from './pages/Tasks';
import EmailIntakeSettings from './pages/EmailIntakeSettings';
import Events from './pages/events/Events';
import EventsSettingsPage from './pages/EventsSettings';
import EventsStaffPage from './pages/EventsStaff';
import EventsChannelsPage from './pages/EventsChannels';
import EventsPromoPage from './pages/EventsPromo';
import Posters from './pages/posters/Posters';
import PosterDetail from './pages/posters/PosterDetail';
import PosterTemplates from './pages/posters/PosterTemplates';
import PosterTemplateDetail from './pages/posters/PosterTemplateDetail';
import PosterPhotos from './pages/posters/PosterPhotos';
import PostersSettings from './pages/posters/PostersSettings';
import Roles from './pages/Roles';
import Admin from './pages/Admin';
import Devices from './pages/Devices';
import Runners from './pages/Runners';
import Agents from './pages/Agents';
import AgentDetail from './pages/agents/AgentDetail';
import AgentRunPage from './pages/agents/RunDetail';
import DeviceHappyHour from './pages/device/DeviceHappyHour';
import DeviceGlutenReduced from './pages/device/DeviceGlutenReduced';
import DeviceEightySix from './pages/device/DeviceEightySix';
import DeviceDecor from './pages/device/DeviceDecor';
import DeviceMenuPage from './pages/device/DeviceMenuPage';
import DeviceScreens from './pages/device/DeviceScreens';
import DevicePrint from './pages/device/DevicePrint';
import DeviceTopper from './pages/device/DeviceTopper';
import DeviceSign from './pages/device/DeviceSign';
import DeviceDescriptions from './pages/device/DeviceDescriptions';
import DeviceAddBeer from './pages/device/DeviceAddBeer';
import DeviceTapSigns from './pages/device/DeviceTapSigns';
import Vault from './pages/Vault';
import Skills from './pages/Skills';
import Jobs from './pages/Jobs';
import Connect from './pages/Connect';
import BrewShell from './pages/cogs/BrewShell';
import BrewTanks from './pages/cogs/Tanks';
import BrewPackaged from './pages/cogs/Packaged';
import BrewSchedule from './pages/cogs/Schedule';
import CogsSetup from './pages/cogs/admin/CogsSetup';
import CogsLoad from './pages/cogs/admin/CogsLoad';
import CogsPlan from './pages/cogs/admin/CogsPlan';
import CogsQueue from './pages/cogs/admin/CogsQueue';
import CogsHistory from './pages/cogs/admin/CogsHistory';
import { BASENAME } from './workspace';
// Console styles, split by area. The order below is the order the blocks sat
// in the old single styles.css and it matters: dark.css redefines the :root
// palette mid-way, and later app files override earlier generic rules.
import './styles/base.css';
import './styles/roles.css';
import './styles/tasks.css';
import './styles/drawer.css';
import './styles/vault.css';
import './styles/responsive.css';
import './styles/dark.css';
import './styles/expenses.css';
import './styles/chat.css';
import './styles/skills-jobs.css';
import './styles/events.css';
import './styles/screens.css';
import './styles/trivia.css';
import './styles/hoppers.css';
import './styles/event-labels.css';
import './styles/devices.css';
import './styles/posters.css';
import './styles/cogs.css';
import './styles/cogs-admin.css';
import './styles/agents.css';
import '@chat/chat.css';

// The console is a desktop tool, not an installable PWA — it deliberately
// registers NO service worker and ships no manifest. The cards SW (scope
// /{slug}/) is taught to ignore /{slug}/web/* so it never caches console
// HTML (see web/app/public/sw.js).

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <BrowserRouter basename={BASENAME}>
      <Routes>
        <Route element={<Shell />}>
          <Route path="/" element={<Launcher />} />
          <Route path="/tasks" element={<Tasks />} />
          <Route path="/tasks/email-intake" element={<EmailIntakeSettings />} />
          <Route path="/tasks/:id" element={<Tasks />} />
          <Route path="/vault" element={<Vault />} />
          <Route path="/vault/:id" element={<Vault />} />
          <Route path="/skills" element={<Skills />} />
          <Route path="/skills/:id" element={<Skills />} />
          <Route path="/events" element={<Events />} />
          <Route path="/events/:id" element={<Events />} />
          <Route path="/events/promo" element={<EventsPromoPage />} />
          {/* Static segments (templates, photos) rank above /posters/:id. */}
          <Route path="/posters" element={<Posters />} />
          <Route path="/posters/templates" element={<PosterTemplates />} />
          <Route path="/posters/templates/:id" element={<PosterTemplateDetail />} />
          <Route path="/posters/photos" element={<PosterPhotos />} />
          <Route path="/posters/:id" element={<PosterDetail />} />
          <Route path="/menu" element={<Menu />} />
          <Route path="/kiosk" element={<Kiosk />} />
          <Route path="/trivia" element={<Trivia />} />
          <Route path="/trivia/:id" element={<TriviaSetup />} />
          <Route path="/trivia/:id/live" element={<TriviaLive />} />
          <Route path="/hoppers" element={<Hoppers />} />
          <Route path="/hoppers/:id/live" element={<HoppersLive />} />
          <Route path="/jobs" element={<Jobs />} />
          <Route path="/jobs/:id" element={<Jobs />} />
          <Route path="/connect" element={<Connect />} />
          <Route path="/admin" element={<Admin />} />
          <Route path="/admin/apps" element={<AppsSettings />} />
          <Route path="/admin/devices" element={<Devices />} />
          <Route path="/admin/runners" element={<Runners />} />
          <Route path="/admin/agents" element={<Agents />} />
          <Route path="/admin/agents/runs/:id" element={<AgentRunPage />} />
          <Route path="/admin/agents/:id" element={<AgentDetail />} />
          {/* Taproom device screens: big targets, one job each. The same
              APIs as the admin pages, gated by the device's capabilities. */}
          <Route path="/device/happy-hour" element={<DeviceHappyHour />} />
          <Route path="/device/gluten-reduced" element={<DeviceGlutenReduced />} />
          <Route path="/device/86" element={<DeviceEightySix />} />
          <Route path="/device/decor" element={<DeviceDecor />} />
          <Route path="/device/menu" element={<DeviceMenuPage />} />
          <Route path="/device/screens" element={<DeviceScreens />} />
          <Route path="/device/print" element={<DevicePrint />} />
          <Route path="/device/topper" element={<DeviceTopper />} />
          <Route path="/device/sign" element={<DeviceSign />} />
          <Route path="/device/descriptions" element={<DeviceDescriptions />} />
          <Route path="/device/add-beer" element={<DeviceAddBeer />} />
          <Route path="/device/tap-signs" element={<DeviceTapSigns />} />
          {/* The brewer's screens: home of the brewhouse iPad, and the
              COGS section for people. Forms open as sheets inside. */}
          <Route path="/cogs" element={<BrewShell />}>
            <Route index element={<BrewTanks />} />
            <Route path="packaged" element={<BrewPackaged />} />
            <Route path="schedule" element={<BrewSchedule />} />
          </Route>
          <Route path="/cogs/setup" element={<CogsSetup />} />
          <Route path="/cogs/load" element={<CogsLoad />} />
          <Route path="/cogs/plan" element={<CogsPlan />} />
          <Route path="/cogs/queue" element={<CogsQueue />} />
          <Route path="/cogs/history" element={<CogsHistory />} />
          <Route path="/admin/trivia" element={<TriviaQuestions />} />
          <Route path="/admin/hoppers" element={<HoppersSettings />} />
          <Route path="/admin/menu" element={<MenuPrintSettings />} />
          <Route path="/admin/happy-hour" element={<MenuHappyHour />} />
          <Route path="/admin/menu-86" element={<MenuEightySixChannel />} />
          <Route path="/admin/events" element={<EventsSettingsPage />} />
          <Route path="/admin/events-staff" element={<EventsStaffPage />} />
          <Route path="/admin/events-channels" element={<EventsChannelsPage />} />
          <Route path="/admin/posters" element={<PostersSettings />} />
          <Route path="/admin/roles" element={<Roles />} />
          <Route path="/admin/integrations" element={<Integrations />} />
          <Route path="/admin/square-shifts" element={<SquareShifts />} />
          <Route path="/admin/widget" element={<Widget />} />
        </Route>
      </Routes>
    </BrowserRouter>
  </StrictMode>,
);
