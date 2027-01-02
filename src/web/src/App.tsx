import { Routes, Route, Navigate } from 'react-router-dom';
import { useAuth } from '@/lib/auth';
import Layout from '@/components/Layout';
import { MessageActivityProvider } from '@/lib/messageActivity';
import Login from '@/pages/Login';
import ChangePassword from '@/pages/ChangePassword';
import MessageRedirect from '@/pages/MessageRedirect';
import APIKeys from '@/pages/APIKeys';
import Webhooks from '@/pages/Webhooks';
import Users from '@/pages/Users';
import Backup from '@/pages/Backup';
import Updates from '@/pages/Updates';
import ModemTest from '@/pages/ModemTest';
import ModemSetup from '@/pages/ModemSetup';
import Modem from '@/pages/Modem';
import { lazy, type ReactNode } from 'react';

// The phone-number metadata (libphonenumber-js) is only needed by these
// pages, so they load on demand and keep it out of the initial bundle.
const Dashboard = lazy(() => import('@/pages/Dashboard'));
const Chats = lazy(() => import('@/pages/Chats'));
const Contacts = lazy(() => import('@/pages/Contacts'));
const SendPolicy = lazy(() => import('@/pages/SendPolicy'));

function ProtectedRoute({ children }: { children: ReactNode }) {
  const { isAuthenticated, mustChangePassword } = useAuth();
  if (!isAuthenticated) {
    return <Navigate to="/login" replace />;
  }
  if (mustChangePassword) {
    return <Navigate to="/change-password" replace />;
  }
  return <>{children}</>;
}

export default function App() {
  return (
    <Routes>
      <Route path="/login" element={<Login />} />
      <Route path="/change-password" element={<ChangePassword />} />
      <Route
        element={
          <ProtectedRoute>
            <MessageActivityProvider>
              <Layout />
            </MessageActivityProvider>
          </ProtectedRoute>
        }
      >
        <Route path="/" element={<Dashboard />} />
        <Route path="/chats" element={<Chats />} />
        <Route path="/chats/new" element={<Chats />} />
        <Route path="/chats/:phone" element={<Chats />} />
        <Route path="/contacts" element={<Contacts />} />
        {/* Pre-chat pages, kept so bookmarks and old links still resolve. */}
        <Route path="/inbox" element={<Navigate to="/chats" replace />} />
        <Route path="/outbox" element={<Navigate to="/chats" replace />} />
        <Route path="/send" element={<Navigate to="/chats/new" replace />} />
        <Route path="/messages/:id" element={<MessageRedirect />} />
        <Route path="/apikeys" element={<APIKeys />} />
        <Route path="/webhooks" element={<Webhooks />} />
        <Route path="/users" element={<Users />} />
        <Route path="/backup" element={<Backup />} />
        <Route path="/updates" element={<Updates />} />
        <Route path="/modem" element={<Modem />}>
          <Route index element={<ModemTest />} />
          <Route path="setup" element={<ModemSetup />} />
          <Route path="send-policy" element={<SendPolicy />} />
        </Route>
        {/* Former standalone pages, now tabs under /modem. */}
        <Route path="/modem-setup" element={<Navigate to="/modem/setup" replace />} />
        <Route path="/send-policy" element={<Navigate to="/modem/send-policy" replace />} />
      </Route>
    </Routes>
  );
}
